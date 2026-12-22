# Tasks: `agy-fallback-worktree-resolution`

> Dependency legend: tasks without blocking dependencies execute in parallel (strictly file-disjoint). Every task includes any existing test updates it triggers so each PR passes `mise run go:test`, `mise run go:lint`, `mise run go:adapters:check`, `mise run go:personas:lint`, `mise run harness-telemetry:test`, `mise run go:test:it`, and `mise run go:it:audit` standalone with only its `depends_on` merged.

- [ ] **T1: Split-root, 4-layer, and stealth `agy-tiers.toml` loading in `internal/tiers`**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `internal/tiers/load.go`, `internal/tiers/agy.go`, `internal/tiers/agy_test.go`, `internal/tiers/load_test.go`
  - **Acceptance:**
    - Exports `tiers.AgyOverridePath = ".agents/agy-tiers.toml"` and updates `agyState` to track `{coreRoot, globalDir, repoRoot, repoHomeDir}` instead of a single `root`.
    - `LoadLayered` initializes `l.agy` whenever `opts.CoreRoot != ""` (including when `opts.RepoRoot == ""` in stealth and user scope).
    - `loadAgy` layers `<coreRoot>/.lotan/adapters/agy-tiers.toml` (only layer permitting `named_agents`) → `<globalDir>/agy-tiers.toml` (via `readPrivate`) → `<repoRoot>/.agents/agy-tiers.toml` (skipped when `repoRoot == ""`) → `<repoHomeDir>/agy-tiers.toml` (via `readPrivate`).
    - Unit tests in `agy_test.go` / `load_test.go` verify split `(CoreRoot, RepoRoot)`, stealth skipping checkout `.agents/agy-tiers.toml`, trusted `0600` home `agy-tiers.toml` layering, and fail-closed refusal of mode-`0644`/symlinked home `agy-tiers.toml`.
    - `mise run go:test` and `mise run go:lint` pass standalone.

- [ ] **T2: User-scope inlined Gemini & Pi persona renderers, `agy` `append`/`override` overlay composition, and user-scope install/verify wiring**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `internal/overlay/overlay.go`, `internal/adapters/user_agents.go`, `internal/adapters/user_agents_test.go`, `internal/adapters/overlay.go`, `internal/adapters/append_override_test.go`, `internal/install/scope.go`, `internal/install/harness.go`, `internal/install/verify.go`, `internal/install/expected_test.go`, `internal/install/gemini_test.go`, `internal/install/verify_test.go`
  - **Acceptance:**
    - Adds `overlay.HasCompositionMarker(content []byte) bool`.
    - Adds `UserGeminiAgentsRoot = ".lotan/harness/gemini/plugins/lotan/agents"`, `UserGeminiAgentPath`, `UserPiAgentsRoot = ".lotan/harness/pi/agents/lotan"`, `UserPiAgentPath`, `RenderUserGeminiAgents`, and `RenderUserPiAgents` in `internal/adapters/user_agents.go`, each returning `(nil, nil)` on synthetic entry sets lacking `ConfigPath` or `.lotan/personas/*.md`.
    - Both renderers inline the stripped canonical `.lotan/personas/<name>.md` body (no repo-relative `.lotan/personas/` pointer), omit `lotan-research`, and preserve exact frontmatter (`tools` role boundaries, `excludeTools`, `model`, `thinking`, `GeneratedMarker`, `Context brief`).
    - Extends `internal/adapters/overlay.go` (`addOverlay` / `composeAgy`) so `append`/`override` persona overlays compose the rendered `agy-<name>.md` adapter alongside `.agents/agents/<name>.md`.
    - Wires `RenderUserGeminiAgents` and `RenderUserPiAgents` into `install.expectedEntries(ScopeUser)` (`internal/install/scope.go`), includes `adapters.UserPiAgentsRoot` in `Target.HarnessDestinations()` (`internal/install/harness.go`) when `t.Scope == ScopeUser && t.Harness.Pi != ""` (so user-scope init plans/reports name `.lotan/harness/pi/agents/lotan -> $PI_CODING_AGENT_DIR/agents/lotan`), and adds `unexpectedUnder(t, adapters.UserPiAgentsRoot, expected, &tracking)` for `ScopeUser` in `internal/install/verify.go` (`verifyWith`), leaving sibling user-owned `$PI_CODING_AGENT_DIR/agents/*.md` untouched.
    - Updates `expected_test.go`, `gemini_test.go` (3 sorted destinations), `verify_test.go`, `append_override_test.go`, and adds `user_agents_test.go`; `mise run go:test`, `mise run go:test:it`, and `mise run go:lint` pass standalone.

- [ ] **T3: Move repo-scope `agy` agents to tracked `.agents/agy-agents/`, retire legacy `.lotan/agy-agents/`, update persona lint & re-render repo adapters**
  - **Owner:** `mid-engineer`
  - **Depends on:** T2
  - **Files:** `.lotan/adapters/adapter.toml`, `.lotan/adapters/templates/agy-persona.md.tmpl`, `internal/adapters/render.go`, `internal/adapters/overlay.go`, `internal/install/verify_adapters.go`, `internal/install/legacy_agy.go`, `internal/install/reconcile.go`, `internal/install/overlay_formulas.go`, `internal/install/verify_adapters_test.go`, `internal/update/publish.go`, `internal/update/publish_test.go`, `internal/personalint/lint.go`, `internal/personalint/owned.go`, `internal/personalint/lint_test.go`, `.agents/agents.json`, `.agents/agy-agents/agy-*.md`, `.lotan/agy-agents/agy-*.md`
  - **Acceptance:**
    - Changes `[targets.agy] personas` in `.lotan/adapters/adapter.toml` to `".agents/agy-agents/agy-{name}.md"`.
    - Adds `{{source_fallback}}` to `.lotan/adapters/templates/agy-persona.md.tmpl` (populated for repo-scope `.lotan/personas/<name>.md` pointers with `` (or `~/.lotan/personas/<name>.md` if `.lotan/` is absent in a worktree)``, stripped in stealth `absolutePointers` and in `composeAgy`).
    - Adds legacy pattern `".lotan/agy-agents/agy-{name}.md"` to `obsoleteAdapters` (`internal/install/verify_adapters.go`, `ScopeRepo`) and implements `retireLegacyAgyAgents(t, before, byPath, allow, &rep)` (`internal/install/legacy_agy.go`): safely unlinks only regular marker-bearing `.lotan/agy-agents/agy-<name>.md` files via `O_NOFOLLOW` + `(Dev, Ino, Ctim)` check once `.agents/agy-agents/agy-<name>.md` matches, records retired paths in `rep.Retired` (NOT `rep.Removed`), trims retired paths from `rep.Unexpected` directly inside `retireLegacyAgyAgents` (working identically for both `fresh` and non-`fresh` reconciles), sorts `rep.Retired`, removes empty `.lotan/agy-agents` dir, and leaves unmarked files intact.
    - Calls `retireLegacyAgyAgents` with `allow = nil` in `finishReconcile` (`reconcile.go`) and gated on `local != nil && local(a.Path)` in `reconcileLocal` (`overlay_formulas.go`) so git-tracked `.lotan/agy-agents/` files are never unlinked in a primary checkout.
    - Updates `internal/update/publish.go`: `publisher.reconcileLocal` includes legacy `.lotan/agy-agents/agy-<name>.md` paths in `p.ignored(t.Root, paths)` (so `local(path)` is `true` only for gitignored/untracked legacy copies in split-install repos), and `mergeReports` merges `local.Retired` into `out.Retired`.
    - Updates `internal/personalint/lint.go` (`ownedTarget` includes `{".agents/agy-agents/", "agy-"}`) and `owned.go` (`lintRendered` accepts `overlay.HasCompositionMarker` alongside backticked source pointers).
    - Runs `mise run go:adapters:render` + `mise run go:generate`: removes committed `.lotan/agy-agents/agy-*.md`, commits `.agents/agy-agents/agy-*.md` and updated `.agents/agents.json`.
    - Updates `verify_adapters_test.go`, `publish_test.go` (covering split-install gitignored `.lotan/agy-agents/` retirement and tracked non-mutation in primary checkout), and `lint_test.go`; `mise run go:test`, `mise run go:adapters:check`, `mise run go:personas:lint`, `mise run go:test:it`, and `mise run go:lint` pass standalone.

- [ ] **T4: User-scope Pi settings activation (`lotan activate --user`)**
  - **Owner:** `mid-engineer`
  - **Depends on:** T1
  - **Files:** `internal/activation/render.go`, `internal/activation/user.go`, `internal/activation/user_test.go`, `internal/cli/activate_cmd.go`, `internal/cli/activate_cmd_test.go`
  - **Acceptance:**
    - Adds pure `activation.RenderUser(in Inputs) ([]byte, error)` merging ONLY `subagents.{agentOverrides,agentOverridesByProvider,reviewerBindings}` into existing JSON while preserving key order and every existing user key (`defaultProvider`, `defaultModel`, `packages`, `extensions`, `enabledModels`, unrelated `subagents` keys), omitting `subagents.modelScope`, and enforcing persona/orchestrator floors.
    - Adds `activation.ActivateUser(opts UserOptions) (UserResult, error)` resolving `HomeDir` / `$PI_CODING_AGENT_DIR` / core root (`~/.lotan` or `~/.lotan/user-assets`), loading user-scope layered tiers + global overlay (`RepoRoot == ""`), refusing symlinked/non-regular/corrupt `settings.json`, writing atomically (`0700` dirs via no-follow walk, preserving file mode or `0600` new), and returning `Changed: false` when bytes already match.
    - Adds `--user` AND subcommand-level `fs.BoolVar(&asJSON, "json", opts.json, "print the JSON document")` to `lotan activate` (`activate_cmd.go`): grammar `lotan [--json] activate [--user] [--json] [profile]`; `--user` rejects any positional arg with exit `2` and supports `--json` before or after `activate` (`lotan.activate.user/v1`); repo-scope `activate <profile>` refuses `--json` with exit `2` (`--json applies to \`activate --user\` only`).
    - Behavioral unit tests in `user_test.go` and `activate_cmd_test.go` pass `mise run go:test` and `mise run go:lint`.

- [ ] **T5: Offline `lotan tiers resolve` CLI subcommand**
  - **Owner:** `mid-engineer`
  - **Depends on:** T1
  - **Files:** `internal/cli/tiers_cmd.go`, `internal/cli/tiers_cmd_test.go`, `internal/cli/dispatch.go`, `internal/cli/argv.go`, `internal/cli/admission_cmd.go`, `internal/itaudit/manifests.go`
  - **Acceptance:**
    - Registers `tiers` in `dispatch.go` (`commandHandlers` + `offlineCommands[tiersSubcommand] = true`), `argv.go` (`usage`), `admission_cmd.go` (`admissionRootUsage` `{...}` choice list so `TestAdmissionRootUsageListsEverySubcommand` passes), and `internal/itaudit/manifests.go` (initial `unit-only:offline tier binding resolver; internal/cli tiers_cmd_test.go`, upgraded to `it:IT-THR-02` in T8).
    - Implements `lotan [--repo TARGET] [--json] tiers resolve [--agy] [--family F] [--provider P] [--user] [--json] <persona>` declaring subcommand-level `fs.BoolVar(&asJSON, "json", opts.json, "print the JSON document")` so `--json` works both before `tiers` and after `tiers resolve`, with split-root worktree resolution (`repoRoot` from `--repo` / `git rev-parse --show-toplevel` / `$LOTAN_REPO`; `CoreRoot` from `repoRoot` → `$LOTAN_REPO` → primary checkout via `layout.GitCommonDir` → `$LOTAN_ASSETS_ROOT` → `home` → `~/.lotan/user-assets`), stealth isolation (`LOTAN_STEALTH=1` or home-local `[repo] mode = "stealth"` sets `RepoRoot = ""` and skips checkout `.agents/*`), outside-repo user-scope fallback, `ValidateAgy` + `ValidatePersonaFloors`, JSON schema `lotan.tiers.resolve/v1`, text output, and exit codes `0` / `1` / `2`.
    - Behavioral unit tests in `tiers_cmd_test.go` pass `mise run go:test`, `mise run go:lint`, and `mise run go:it:audit` standalone.

- [ ] **T6: `lotan fallback status` `effective_reason` diagnostics**
  - **Owner:** `junior-engineer`
  - **Depends on:** none
  - **Files:** `internal/cli/fallback_cmd.go`, `internal/cli/fallback_cmd_test.go`
  - **Acceptance:**
    - Adds additive `EffectiveReason string` (`json:"effective_reason,omitempty"`) to `agyFallbackPayload`, populated when `(p.Active || p.Forced) && !p.Effective` with deterministic tokens `api-billing-mode`, `policy-off`, `outside-repo-unconfigured` (when `layout.GitCommonDir == ""`), `provider-unconfigured`, or `agy-unavailable`; omitted when effective or inactive.
    - `renderAgyFallback` appends the human explanation parenthetically to `  effective: false (...)` when `EffectiveReason != ""`.
    - Unit tests in `fallback_cmd_test.go` cover all five non-effective reasons (including outside-repo `cwd = ~`), plus inactive/effective omission; `mise run go:test`, `mise run go:test:it`, and `mise run go:lint` pass standalone.

- [ ] **T7: `launch.mjs` Go-resolver migration (retire `resolve.py`) and `reviewer-routing.ts` worktree/stealth/user-scope discovery, fail-closed gating, persona parity & `pi-subagents 0.91.0` fix**
  - **Owner:** `senior-engineer`
  - **Depends on:** T3, T5
  - **Files:** `.lotan/scripts/antigravity_delegate/launch.mjs`, `.lotan/scripts/antigravity_delegate/resolve.py`, `.lotan/harness/lotan/src/reviewer-routing.ts`, `.lotan/harness/lotan/test/reviewer-routing.test.ts`
  - **Acceptance:**
    - `launch.mjs` invokes `lotan tiers resolve --agy <persona> --json`, validates non-empty `model` and `effort`, and spawns `agy`; deletes `.lotan/scripts/antigravity_delegate/resolve.py`.
    - `reviewer-routing.ts` adds `architecture-documenter`, `ux-designer`, and `video-producer` to `DELEGABLE_BUILD_PERSONAS`, dynamically discovers `add`-mode overlay `author`/`review` personas from `~/.lotan/overlay/overlay.toml` and (when `LOTAN_STEALTH !== "1"`) `<cwd>/.agents/overlay/overlay.toml` (excluding `build-orchestrator` and `lotan-research`), replaces static `BUILD_SET.has(t.persona)` at `reviewer-routing.ts:580` with the per-session dynamic `buildSet.has(t.persona)` so `add`-mode overlay `author` personas route to the build branch, and threads overlay review personas into both `readReviewerBindings` and `fallbackRoute`.
    - Implements 3-tier fallback (`cwd` → stealth `$LOTAN_RENDERED_ROOT`/`$LOTAN_ASSETS_ROOT` → user scope `$PI_CODING_AGENT_DIR` / `~/.lotan`, plus `$LOTAN_REPO` for `launch.mjs`).
    - Gates `lotan-agy-<persona>` registration fail-closed on actually discoverable `agy-<persona>.md` in `~/.gemini/config/plugins/lotan/agents/`, `~/.gemini/config/agents/`, or non-symlink-escaping workspace `.agents/agents.json` targets strictly inside `realpath(cwd)` (rejecting symlink escapes and unreadable sandboxed paths).
    - Rewrites blocking (`async: false`) single-call `lotan-agy-*` invocations to `{ async: false, tasks: [{ agent, task }] }` instead of `workflow: "parallel"` (updating `agyEligible` guard from `"args"` to `"tasks"`).
    - Adds injectable `home?: () => string` to `ReviewerRoutingDeps` and comprehensive tests in `reviewer-routing.test.ts`; `mise run harness-telemetry:test`, `mise run go:generate`, `mise run go:test`, and `mise run go:lint` pass standalone.

- [ ] **T8: Tier-1 integration journey (`IT-THR-02`), manifest binding, and documentation updates**
  - **Owner:** `mid-engineer`
  - **Depends on:** T3, T4, T5, T6, T7
  - **Files:** `internal/itest/seam_throttle_test.go`, `internal/itaudit/manifests.go`, `docs/scheduler.md`, `docs/scheduler-payload.md`, `docs/agent-tooling.md`
  - **Acceptance:**
    - Extends `IT-THR-02` (`internal/itest/seam_throttle_test.go`) to exercise: outside-repo `lotan fallback status --json` (`effective_reason: "outside-repo-unconfigured"`) & missing-`agy` `effective_reason: "agy-unavailable"`; linked git worktree without `.lotan/` running `lotan tiers resolve --agy` with worktree `.agents/agy-tiers.toml` & `.agents/overlay/` overrides plus `LOTAN_STEALTH=1` checkout isolation; `lotan init --user --yes` + `lotan verify --user` + `lotan activate --user` verifying inlined `~/.gemini/config/plugins/lotan/agents/agy-*.md`, `$PI_CODING_AGENT_DIR/agents/lotan/*.md`, user-key & sibling-agent preservation, and `subagents` merge without `modelScope`.
    - Updates `IT-THR-02` `SpecRefs` with ONLY existing canonical headings (`openspec/specs/lotan/harness/spec.md#Dynamic N-provider cross-family reviewer routing`, `openspec/specs/lotan/harness/spec.md#Fallback subagent delegation via antigravity_delegate`, `openspec/specs/lotan/payload/spec.md#Three-layer overlays with opt-in \`append\` and \`override\` modes`, `openspec/specs/lotan/tiers/spec.md#Bindings resolve per persona and provider`, `openspec/specs/lotan/cli/spec.md#Fallback management subcommand` — do NOT reference unarchived `ADDED` delta headings until OpenSpec archive promotes them) and upgrades `"tiers"` and `"activate"` coverage in `internal/itaudit/manifests.go` to `"it:IT-THR-02"`.
    - Updates `docs/scheduler.md`, `docs/scheduler-payload.md`, and `docs/agent-tooling.md` to document dual-tier `agy` agent placement, user-scope Pi agents + `lotan activate --user`, `lotan tiers resolve`, `lotan fallback status` `effective_reason`, and `.lotan/agy-agents/` → `.agents/agy-agents/` migration.
    - `mise run go:test`, `mise run go:test:it`, `mise run go:lint`, `mise run go:it:audit`, `mise run go:adapters:check`, `mise run go:personas:lint`, and `mise run harness-telemetry:test` all pass cleanly.
