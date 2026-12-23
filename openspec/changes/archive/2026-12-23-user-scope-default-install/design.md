# Design: User scope is the default install (`user-scope-default-install`)

## Architecture overview

Each invocation resolves one scope from the repository it runs in, and every consumer of an asset path asks one resolver: `config.ResolveLayout`, which `assetroots.Resolve` maps to `Roots`.

| Scope | Detected when | Core root | Formulas | Rendered root | Tracker |
| --- | --- | --- | --- | --- | --- |
| `source` | `config.IsLotanSource(layout)` | the checkout | the checkout `.beads/formulas/` | the checkout | the checkout `.beads/` |
| `consumer` | any other Git repository | `~/.lotan/user-assets` | `~/.beads/formulas` | `~/.lotan/repos/<hash>/rendered` | `<checkout>/.beads/` when present, else `~/.lotan/repos/<hash>/tracker` once `init` created it |
| `user` | outside any repository | `~/.lotan/user-assets` | `~/.beads/formulas` | `~/.lotan/user-assets/rendered` | none |

The user layers are the same in every scope: `UserLayerDir = ~/.lotan/overlay`, and `RepoLayerDir = ~/.lotan/overlay/repos/<key>` (consumer and source). Runtime state stays at `~/.lotan/repos/<hash>/` (`Layout.RepoDir`). Harness entries still go to the harness user directories (`internal/install/harness.go`).

```
payload ──install──▶ ~/.lotan/user-assets/.lotan/**    (core .md rewritten to absolute paths)
        ├─────────▶ ~/.beads/formulas/*.formula.toml  (rewritten)
        ├─────────▶ $PI_CODING_AGENT_DIR/agents/lotan, ~/.gemini/... (inlined personas, rewritten)
        └─render──▶ ~/.lotan/user-assets/rendered/     (core + ~/.lotan/overlay)
                    ~/.lotan/repos/<hash>/rendered/    (core + ~/.lotan/overlay + ~/.lotan/overlay/repos/<key>)
                       .agents/{skills,agents,agy-agents}, .pi/settings.json, .claude/, .codex/
```

## Decisions (the 13 design questions)

1. **Source detection.** The detector is `config.IsLotanSource(l Layout) bool`. It is true only when `internal/payload/gen/main.go` is a regular file at the worktree root **and** the `origin` or `upstream` remote (read from the common-dir Git config) normalizes to host `github.com`, `tehomio/lotan`. Repository contents cannot set a remote.
   - CI's `actions/checkout` origin passes. A contributor fork passes once it has an `upstream` remote. Linked worktrees share the common dir's remotes, so they pass.
   - Skill and bench eval `Worktree` trials are linked worktrees of the real checkout and keep source scope. Fixture-copy trials have no remote and run as consumers under their private `HOME`.
   - `install.IsPayloadSource` and every other check are replaced by this one function.
2. **One user core root: `~/.lotan/user-assets`.** It is the only root the sandbox can bind read-only without exposing `~/.lotan` tokens. The `--user` home-root layout used `~/.lotan/{adapters,personas,schemas,scripts,skills,workflows,pi-resources}`, which sit inside the masked private root. Formulas go to `~/.beads/formulas`, bd's user search path.
   - **Migration.** `init`, `update` and the release watch delete legacy home-root files whose bytes equal the payload of a recorded release, or that carry the generated marker. `verify` reports the rest as `legacy-user-core`.
3. **Absolute references, rewritten at install.** `install.RewriteCoreRefs(entries, coreRoot)` runs inside `ExpectedEntries` for the user target only. It covers these files:
   - `.md` under `.lotan/{skills,workflows,personas}/` (including `references/`)
   - `.beads/formulas/*.formula.toml`
   - the inlined Pi and Gemini persona agents

   In those files, every token `(../)*.lotan/<path>` whose `<path>` names a payload **file** exactly is replaced with `<coreRoot>/.lotan/<path>`.
   - Not rewritten: directory mentions, placeholders (`.lotan/skills/<name>.md`) and scripts (code).
   - Digests are computed over the rewritten bytes, so `verify` and the record compare against the same expectation. bd reads the rewritten formulas unchanged.
   - `coreRoot` must match `^[A-Za-z0-9._/@+-]+$`. A home with spaces or shell metacharacters makes `init` refuse with exit 1, naming the path, rather than emit unquoted shell.
   - Sources in this repository stay repo-relative. **No package edits `.lotan/workflows/` or formula sources.** One isolated package edits four `.lotan/skills/` lines that tell agents to pass `--user` (`skill-text-drop-user-flag`). It triggers the mandatory `lotan skill eval` for those four skills.
4. **Layering.** Only `config.toml` has machine-local layers, because only it carries machine paths (worker commands, token files). Lowest precedence first:
   - **config.toml:** built-in < `~/.lotan/overlay/config.toml` < `~/.lotan/config.toml` < committed `.agents/lotan.toml` (allowlist, `enterprise.go`) < `~/.lotan/overlay/repos/<key>/config.toml` < `~/.lotan/repos/<hash>/config.toml` < `$LOTAN_CONFIG` < `--config`.
   - **lifecycle, tiers, agy-tiers, blast-radius:** core < `~/.lotan/overlay/<file>` < committed `.agents/<file>` < `~/.lotan/overlay/repos/<key>/<file>`.
   - **Overlays:** `~/.lotan/overlay/` < `~/.lotan/overlay/repos/<key>/`. There is no committed layer.

   Dotfiles tracks `~/.lotan/overlay/` (portable: `usage.auth_keys`, tracker host and port, lifecycle, personas), never machine files. Overlay files keep the private-file rule (owner-owned, regular, not symlinked, `0600`). The overlay walker ignores the reserved root entries `repos/`, `config.toml`, `lifecycle.toml`, `tiers.toml`, `agy-tiers.toml` and `blast-radius.toml`.
5. **owner/repo key.** The key comes from `origin` only, lowercased.
   - `github.com`: `<owner>/<repo>`. Any other host: `<host>/<owner>/<repo>`, port stripped.
   - Each segment must match `^[a-z0-9][a-z0-9._-]{0,99}$` and must not be `.` or `..`; otherwise the key falls back.
   - With no origin, a local-path origin, or an unparseable or unsafe origin, the key falls back to `Layout.RepoKey` (64-hex path hash).
   - One parser, `config.ParseRemote`, serves both this key and source detection. `repos.ParseOriginOwnerRepo` delegates to it.
6. **Harness delivery.**
   - **Skills.** Both rendered roots carry the full suite with absolute pointers. The private `pi-resources` wrappers, `LIFECYCLE_SKILLS` and `RenderUserSkills` are deleted.
     - *Scope check.* The Lotan extension asks `lotan --repo <cwd> --json config --paths` (2 s budget, cached per cwd) for `scope`. If that lookup fails, it detects `source` itself: the git toplevel must hold `internal/payload/gen/main.go` and the `origin` or `upstream` remote must be `tehomio/lotan`. The old `REPO_MARKERS` are dropped, because a consumer with committed wrappers or a forged `adapter.toml` would match them.
     - *Interactive sessions.* The extension offers nothing in `source` scope, where stock Pi finds the committed `.agents/skills`, or when `LOTAN_RENDERED_ROOT` is set. In a consumer it offers each `<rendered_root>/.agents/skills/<name>` that is not already a project skill (`.agents/skills/<name>/SKILL.md` from cwd up to the git toplevel, Pi's rule). Outside a repository it offers the same from `~/.lotan/user-assets/rendered/.agents/skills`.
     - *Panes.* Each gets one `pi --skill <rendered>/.agents/skills/<name>` per rendered skill that the worktree does not commit.
     - *Which copy wins until PR (a).* Pi keeps the first skill of a name and its order is unspecified, so Lotan never offers a duplicate name. A committed consumer wrapper therefore stays the skill Pi uses until that repository's PR (a), with no duplicate warning. Those wrappers point at repo-relative `.lotan/...`, which dangles in worker worktrees, so today's first-read failure rate persists in a repository until its PR (a). That is why PR (a) should follow the release promptly.
   - **Personas.** Core personas stay inlined user agents under `$PI_CODING_AGENT_DIR/agents/lotan/`. Overlay personas (global and per-repo) come from `<rendered>/.agents/agents/*.md`.
     - *Registration.* At `session_start` the extension registers each one as the runtime agent `lotan-ovl-<name>` through `pi-subagents:runtime-agent-register:v1`, with model and thinking from `<rendered>/.pi/settings.json`. It disposes every handle on a repeat `session_start` and on `session_shutdown`.
     - *Why a namespaced name.* pi-subagents re-checks runtime agents against every configured agent (builtin, package, user and project, names and aliases) on each `subagent` call, and throws on a collision (`assertNoConfiguredCollision`). A plain-name registration would therefore break every subagent call in tevel while its committed `.agents/agents/infra-devops-engineer.md` exists, and mirroring discovery for builtins, packages, aliases and `agentScanDirs` is fragile.
     - *Skip check.* The extension also skips (never registers) when `lotan-ovl-<name>` is itself already configured anywhere pi-subagents looks, so no registration can throw. Those places are the nearest project root's `.pi/agents/**` and `.agents/**` (nearest ancestor with `.pi` or `.agents` below home, or the git toplevel under `projectRootResolution = "git-root"`), `$PI_CODING_AGENT_DIR/agents/**`, and every `subagents.agentScanDirs` root. It also skips when the register call returns no result or `ok: false`.
     - *Call rewrite.* A `subagent` call naming `<name>` is rewritten to `lotan-ovl-<name>` in that repository's sessions, the same mechanism that already rewrites review personas. So the user-level overlay copy wins over a leftover committed project agent.
   - **agy overlay personas.** `agy --agent` only finds agents in `~/.gemini/config/plugins/lotan/agents/`, `~/.gemini/config/agents/` or `<cwd>/.agents/agents.json`.
     - *Installed copies.* The user install writes every overlay-derived agy agent of each registered repository (an add-mode persona, or a core persona an overlay appends to or overrides) into the Lotan-owned plugin directory. The file is `agy-ovl-<h8>-<name>.md`, where `h8` = first 8 hex of `sha256(owner_repo_key || repo_key)`, with a matching frontmatter `name`, the generated marker and a `lotan-overlay-repo` line. The name passes agy's and launch.mjs's `^[a-z0-9][a-z0-9-]*$` rule. Two repositories with the same persona name get different files.
     - *Session wiring.* The extension registers `lotan-agy-<name>` only in sessions whose repository hash is `h8`. It passes `ovl-<h8>-<name>` as launch.mjs's new optional 4th argument, so `agy --agent agy-ovl-<h8>-<name>` runs while the tier binding still resolves by persona from cwd.
     - *Ownership and cleanup.* `verify` expects exactly these files for the repositories in `~/.lotan/repos.json` and flags any other `agy-ovl-*` file as `Unexpected`. `init` and `update` retire marker-bearing `agy-ovl-*` files whose overlay or repository is gone, and report an unmarked one.
     - *What is lost.* Overlay personas have no agy agent in sessions outside any repository.
   - **Claude and Codex panes** keep `--add-dir <rendered>/.claude` and `CODEX_HOME=<rendered>/.codex` for every consumer pane.
   - **Settings.** `<rendered>/.pi/settings.json` drives the scheduler's pane model and reviewer routing. The scheduler never reads a consumer's committed `.pi/settings.json`. `~/.pi/agent/settings.json` gets the user-ladder subagent bindings, because pi-subagents reads only user and project settings.
7. **`deploy_adapter`** is local-only, set in user lifecycle layers. Its value is `"deploy"`; the legacy `".agents/overlay/deploy"` is accepted as an alias with a warning. It resolves to the absolute `<RepoLayerDir>/deploy`, which must be a directory. `deploy/` is allowed only in the per-repo user overlay. A committed `deploy_adapter` is warned about and ignored. `appendOverlayOwners` reads the user overlay manifests.
8. **Tracker identity.**
   - **Shape, host and port** come from the config user layers. The built-in default shape is `local`; a per-repo user `shape = "local"` opts out of a server default. A tracker kept under `~/.lotan` is always local.
   - **Database** is `dolt_database` from `<TrackerDir>/.beads/metadata.json`, falling back to the primary checkout's file. A server shape without it is `identity-invalid`, naming the file.
   - **Probe check.** The probe must match mode, `running`, host, port **and** database. tevel and zaphon share one server, so the database check catches a `BEADS_DOLT_*` environment or `--database` pointing at the wrong repository. bd itself refuses a `project_id` mismatch.
   - **Loaded-config view.** `Tracker.Identity()` (the loopback sandbox port forward in `worker_cmd.go`) needs only shape, host and port. The server shape no longer requires `server_database`, so the isolated-sandbox Dolt forward keeps working. Only the shared reader adds the metadata database.
   - **bd fallback.** `bead_tracker.py`'s fallback for a missing or too-old `lotan` no longer reads a committed `[tracker]`. It reports `identity-unavailable` and probes nothing (fail closed).
   - **Retired keys.** Committed `shape`, `server_host` and `server_port`, and `server_database` in any layer, are retired: warned about once and ignored. The committed policy therefore stays loadable by older binaries.
   - **tehomio/lotan** keeps `.beads/metadata.json` untracked and uses the primary-checkout fallback above. Its committed identity stays until a follow-up PR after the release, because the released binary halts claims (`identity-missing`) without it. The one-time `[tracker]` seed runs in this repository too.
9. **Commands by scope** (`--user`/`--stealth` exit 2 everywhere, naming the plain command):

   | Command | consumer repository | tehomio/lotan | outside a repository |
   | --- | --- | --- | --- |
   | `init` | migration, user core, formulas, user render plus Pi user settings, repo render plus `.pi/settings.json`, tracker (`bd init` under `~/.lotan` only without `.beads/`), sandbox keys in `repos/<hash>/config.toml`, registry touch, retire the untracked legacy `.lotan/` when no run is live; zero checkout writes | repo scope as today (core only, no user overlay rendered into the checkout) | user core, formulas, user render, Pi user settings |
   | `update` / release watch | binary, migration, user core (fresh install when `~/.lotan/user-assets` is empty on a host with a legacy core, a user record or registered repos), re-render every registered consumer, retire untracked checkout `.lotan/` and `.beads/formulas/lotan-*`/`mol-lotan-*` when no run is live | binary, user core; the checkout is never reconciled, after the one-time `[tracker]` seed | binary, global migration, user core, registered renders |
   | `verify` | user core, repo render, layers, sandbox, plus findings: committed `.lotan/**`, marker-bearing `.agents/{agents,agy-agents,skills}`, `.beads/formulas/lotan-*`, `.agents/overlay/`, Lotan keys in `.pi/settings.json`, non-allowlisted committed keys, misplaced lifecycle tables, legacy user core, unmigrated legacy layer files, per-repo overlay formulas | repo scope plus misplaced tables | user core |
   | `activate` | re-render repo `.pi/settings.json` and merge user Pi bindings; `<profile>` exits 2 | `activate <profile>` as today | merge user Pi bindings |
   | `tiers resolve` | user core + user layers + committed `.agents/*tiers.toml` | checkout core + layers | user core + `~/.lotan/overlay` |

   `update` targets the user scope only, in every scope. The asset-update PR publisher (`internal/update/publish.go`, `install.ReconcileLocal*`, `ReconcileInstalled`) has no remaining caller and is deleted. Untracked checkout formulas are retired because bd searches `<checkout>/.beads/formulas/` before `~/.beads/formulas/`, so stale repo-relative copies would shadow the absolute ones.
10. **In-place upgrade.**
    1. The release watch of the old binary swaps the binary.
    2. **The old binary's child call fails, and that is fine.** The old release's `update.Apply` swaps first, then runs the new binary as `update --assets-only --user` (`AssetsArgv`). The new binary exits 2 on `--user` (settled decision 2). `reconcileTargets` records that as a failed `AssetRun`, not an error.
       - `ReleaseWatch.check` takes the `res.Swapped && !AssetsOK()` branch: it advances `Current`, warns "reconciling installed assets failed", and records nothing.
       - `SourceWatch` sees the changed executable, runs the new binary's reload preflight, and restarts the loop into it. The new image's `ReleaseWatch` starts with `pending = true`, so its start reconcile installs the user core.
       - The upgrade is therefore not blocked, and `--user` keeps exiting 2 with no tolerance added. The new binary's preflight must accept every old config, which holds because `[repo]`, committed tracker keys and misplaced tables only warn.
       - A manual `lotan update` run by the old binary also swaps and then reports the failed child. The operator then runs `lotan init --yes` (or `lotan update --assets-only`) with the new binary.
       - The new `AssetsArgv` drops the scope flag (`update --assets-only`, one user target). The exit statuses are unchanged.
    3. At start, a release-build loop runs the migration, then the user-core reconcile (fresh install when `~/.lotan/user-assets` is empty), then its own render and the checkout retirement (deferred while runs are live), all before the first dispatch. A failure warns on stderr and in `status`, and dispatch continues on whatever exists. Dev builds, including Tier-1, are unaffected.
    4. Nothing deletes a primary checkout's untracked `.lotan/` or `.beads/formulas/lotan-*` while a run is live, so in-flight worktrees and molecules keep their old copies.
    5. The operator runs dotfiles `--personal`, then `lotan init --yes` in each repository.
    6. A consumer's PR (a) merges only once no run spawned before the upgrade is live.

    tevel's `init.sh` (`lotan init --user --yes`) exits 2 until its PR (a) changes it to `lotan init --yes`. That affects only manual machine setup.

    **Rollback.**
    1. Pin the previous `lotan`.
    2. Restore `~/.lotan/overlay` from `~/.lotan/migrations/user-scope-default-install/overlay.orig/`. The migration snapshots it before its first write, because older binaries refuse `repos/` inside the global overlay.
    3. Run the old `lotan init --user --yes`.

    The migration copies forward and never deletes the old user files.
11. **`[ux]` and other lifecycle tables in a config layer.** Any of the top-level tables `quality_gates`, `prepare`, `terminal_gate`, `handoff`, `deploy_adapter`, `security_trigger`, `package_owners`, `review`, `hooks`, `release`, `acceptance`, `spec_tests`, `architecture` or `ux` produces one warning per layer naming the table and `lifecycle.toml`, and a `verify` finding (exit 1). It is not a load error, so zaphon keeps loading until its PR (a).
12. **Prompt defaults.**
    - `supervisor = [".lotan/skills/lotan-scheduler.md", ".lotan/skills/lotan-drain.md"]`
    - `worker = [".lotan/workflows/lotan-build.md", ".lotan/skills/lotan-research.md", ".beads/formulas/lotan-build.formula.toml", ".beads/formulas/lotan-build-direct.formula.toml", ".beads/formulas/lotan-research.formula.toml"]`

    `prompts.Resolve` maps `.lotan/` patterns to `CoreRoot` and `.beads/formulas/` patterns to `FormulasDir`, and follows absolute core references below `CoreRoot`. A user-core update therefore moves the fingerprints and soft-refreshes panes. `AcceptanceGrantsSentence` names the `lotan-epic-acceptance` workflow skill instead of a repo-relative path.
13. **Sequencing with active changes.** The design has no semantic conflict with any active change; the overlaps are file-level.
    - **`drain-deploy-authorization`**: shares `internal/cli/worker_cmd.go` and `internal/sandbox/*`. It merges in either order with `roots-and-runtime`; whichever lands second rebases.
    - **`agentic-release-pipeline`, `devops-velocity-self-healing`, `closed-loop-qa-escaped-defects`, `appsec-review-and-cve-triage`**: share `internal/config/{load,enterprise,types}.go`, `internal/lifecycleconfig/{resolve,validate}.go`, `internal/update/*` and `internal/cli/update_cmd.go`. Additive table work rebases onto `config-user-layers` and `cli-scope-commands`.
    - **`legacy-spec-coverage-backfill`**: must not add `@spec-ref` annotations for the requirements this change REMOVES. Its cli, configuration and payload clusters either run after this change archives or drop those bindings.

## Interfaces

- `internal/config`
  - `ParseRemote(url string) (host, owner, repo string, ok bool)`
  - `Layout` gains:
    - `OwnerRepoKey string` (`""` means the hash fallback)
    - `LotanSource bool`
    - `UserLayerDir`, `RepoLayerDir`, `UserCoreRoot`, `FormulasDir`, `UserRenderedRoot string`
  - `IsLotanSource(Layout) bool`
  - `LifecycleOptions` and `TierLoadOptions` take the core root and layer dirs from `Layout`.
- `internal/assetroots`: `Roots{Scope, RepoRoot, CoreRoot, FormulasDir, RenderedRoot, TrackerDir, OpenSpecRoot, UserLayerDir, RepoLayerDir, RepoHomeDir}`. `WorkerEnv()` sets `LOTAN_ASSETS_ROOT`, `LOTAN_RENDERED_ROOT`, `LOTAN_TRACKER_DIR`, `LOTAN_OPENSPEC_ROOT` and (externalized only) `BEADS_DIR` for consumer scope. `LOTAN_STEALTH` is removed.
- `internal/overlay`: `UserLayers(userDir, repoDir string) []LayerSpec` replaces `Layers` for every runtime reader. `Layers` is deleted in `retire-repo-mode`. `overlay.Load` remains for the authoring lints only.
- `internal/install`
  - `ResolveTarget(Layout) (Target, error)`. A user `Target` carries `FormulasDir`. `.beads/formulas/` paths split onto it.
  - `RewriteCoreRefs`
  - `InstallRepoRender(Roots, Options)` replaces `InstallStealth`.
  - `MigrateUserLayout(Layout) (MigrationReport, error)`, `RetireCheckoutInstall(Roots, live bool)`
- `internal/adapters`: `RenderUserAgyOverlay(repoKey, rendered)` (the agy overlay agents)
- `internal/activation`: `ActivateRendered` and `CheckRendered` (the `*Stealth` names stay as wrappers until `retire-repo-mode`)
- `lotan config --paths` adds `scope`, `core_root`, `formulas_dir`, `rendered_root`, `user_layer_dir`, `repo_layer_dir`, `owner_repo_key` and `repo_key`. The extension and `blast_radius.py` read these.
- `.lotan/scripts/antigravity_delegate/launch.mjs`: an optional 4th argument `agyName` (`ovl-<h8>-<name>`).
- Retired configuration: the `[repo]` table (`mode`), committed `[tracker] shape|server_host|server_port`, and `server_database` in any layer. Each is warned about once and ignored.

## Failure modes

| Case | Handling |
| --- | --- |
| Forged source marker in a hostile repository | No `tehomio/lotan` remote, so the repository stays consumer and its `.lotan/` is never read. |
| Home path needs shell quoting | `init` and `update` refuse with exit 1, naming the path. Nothing is written. |
| User core missing or partial at pane spawn | `--skill` and read-only binds are added only for directories that exist. `status` and `verify` report missing assets. Panes behave as today. |
| Sandboxed pane | `CoreRoot`, `RenderedRoot`, `RepoLayerDir` and `~/.lotan/overlay/{skills,workflows,personas,scripts}` are re-exposed read-only when they exist. Tokens and other repositories' layer directories stay masked. |
| Overlay name collisions across repos | None. Pi runtime agents are registered per session as `lotan-ovl-<name>`, and agy files are named `agy-ovl-<h8>-<name>`. |
| Overlay persona with the same name as a committed project agent | No throw: the runtime name is namespaced. Calls are rewritten to the user-level copy. |
| Old binary's `update --assets-only --user` child | The new binary exits 2. The swap stands, and the restarted image's start reconcile heals it (decision 10). |
| Stale untracked checkout formulas | Retired by `init`, `update` and the release watch when no run is live; reported as deferred otherwise. |
| Per-repo overlay formula | Refused at render and reported by `verify`. bd has no per-repository formula path outside the checkout. Global overlay formulas go to `~/.beads/formulas`. |
| Server shape, wrong database in env | `server-mismatch`, nothing committed, the claim halts. |
| Committed hostile `.agents/lotan.toml` key | Refused as today (fail closed, exit 2). Overlays, `.pi/settings.json` and the marker are ignored. |

## Known limits

- **Nested fanout.** pi-subagents runtime agents (`lotan-ovl-*`, `shachar-review-*`, `lotan-agy-*`) work for direct foreground and async spawns, but not inside nested `subagent` fanout children. This matches today's reviewer agents.
- **Dead relative links.** Relative Markdown links from installed core to Lotan source docs, such as `../../docs/testing.md` in `lotan-build.md`, do not resolve under `~/.lotan/user-assets/`. Fixing that means editing `.lotan/workflows/`, which triggers the skill eval, so it is left for a later change.
- **Per-repo tier overrides.** These do not change pi-subagents child models for core personas, which follow the user ladder in `~/.pi/agent/settings.json`.
- **Per-repo overlay formulas** are refused.
- **Interactive Claude and Codex sessions** in consumer repositories get Lotan skills only in panes.
- **Overlay personas outside any repository** have no agy agent.
- **Committed consumer wrappers** win, and dangle in worktrees, until that repository's PR (a).

## Testing approach (docs/testing.md)

Unit tests cover:

- remote parsing and the key (case, ports, hosts, traversal, no remote) and source detection (marker plus remote, fork with upstream, forged marker, linked worktree)
- the rewrite (file-only matches, placeholders, refusal on unsafe roots) and digest round-trip
- layer order and the misplaced-table warning
- tracker identity matrix (user default, per-repo override, metadata database, retired keys)
- overlay reserved entries and the deploy location
- `Roots`, `WorkerEnv`, harness flags and sandbox binds
- migration copy-forward and idempotence
- CLI flag refusal

TypeScript `node:test` suites cover extension discovery and runtime-agent registration. Tier-1 journeys cover the cross-process contract (below). No test asserts prose, config values or file inventories. The one exception that looks like a file check is the rewrite check: it asserts that every core path a consumer formula names *resolves* from a linked worktree with no `.lotan/`. That is the production failure.

## IT Impact

No net new Tier-1 scenarios (count unchanged).

- **Fixture move (`config-user-layers`).** Tier-1 checkouts have a local origin, so they are consumers. The harness helpers that commit `.lotan/adapters/*` into the checkout move those fixtures to `e.Home/.lotan/user-assets/.lotan/adapters/` in the same package that switches the core root. The helpers are `newCondWorld` and `seam_conductor_test.go:2372`, `isoWriteLifecycle`, `thrWorld` and `useLadder`, `seam_hub_test.go:534` and `live/seam_dolt_live_test.go:203`. No binding changes.

- **Update `IT-TRUST-02`** (`seam_trust_test.go`): becomes consumer zero-commit onboarding with plain `lotan init --yes`. Hostile committed `.agents/overlay/`, `.pi/settings.json` and a forged `internal/payload/gen/main.go` are ignored. An allowlisted committed key is honored. `HEAD`, the tree and `git status` are unchanged. `verify` reports the leftovers and a misplaced `[ux]`. `--stealth` and `--user` exit 2. Pre-archive binding: `Invariant: "isolation:consumer-zero-commit"`, dropping both stealth SpecRefs.
- **Update `IT-ISO-06`** (`seam_isolation_test.go`): install, verify and update the user core in a consumer repository.
  - Every `.lotan/` path named by the installed `lotan-build` formula and workflow resolves from a linked worktree without `.lotan/`.
  - A per-repo append overlay under `~/.lotan/overlay/repos/<key>/` reaches the rendered adapter.
  - Drop the "Three-layer overlays" SpecRef and keep the other four.
- **Update `IT-THR-02`** (`seam_throttle_test.go`): `thrUserScopeAgents` runs `init`, `verify` and `activate` outside a repository without `--user`. `thrWorktreeTiersResolve` resolves from the user core plus the worktree's committed `.agents/agy-tiers.toml`, ignoring `.agents/overlay/`, and the `LOTAN_STEALTH` leg is deleted. A registered repository's overlay persona installs `agy-ovl-<h8>-<name>.md`, and removing the persona retires it. Drop the "Three-layer overlays" SpecRef.
- **Update `IT-COND-06`** (`seam_conductor_test.go`): the identity comes from `~/.lotan/overlay/config.toml` plus `.beads/metadata.json`. A metadata database mismatch is `server-mismatch`, and the default local shape replaces `identity-missing`. Keep the "A failed or contradicting tracker probe halts a claim" SpecRef with `// itaudit:drift-reviewed=user-scope-default-install`. Replace the three removed SpecRefs with `Invariant: "wiring:user-level-tracker-identity"`.
- **Update `IT-COND-01`** (`seam_conductor_test.go`): the spawned consumer pane's environment carries `LOTAN_ASSETS_ROOT` and `LOTAN_RENDERED_ROOT`, and editing the installed `lotan-research.md` moves the next spawn's `prompt_fingerprint`. Its existing SpecRefs are unchanged.
- **Retire:** none.

## `[spec_tests]` binding plan

`[spec_tests]` uses `coverage_mode = "diff"` and `require_every_spec = true`, and `itaudit` indexes only canonical specs. Before archive, therefore, the four journeys above bind through `Invariant`, following the `IT-TRUST-04` and `drain-deploy-authorization` precedent. At archive, the consolidation step applies the deltas, then rebinds:

| Requirement (delta) | Bound by |
| --- | --- |
| cli `Lotan resolves one install scope per invocation`, `Plain lotan init onboards a consumer repository without writing to it`, `verify reports leftover committed Lotan assets and misplaced settings`, `Sandbox posture verification and unsandboxed consumer warnings`; configuration `Committed repository settings are optional allowlisted overrides and committed overlays are never read`, `Misplaced lifecycle tables in a configuration layer are reported`, `Home-scoped configuration and default state` (MODIFIED) | IT-TRUST-02 |
| cli `update and the release watch reconcile the user core and every registered consumer render`, `lotan config --paths reports the resolved asset roots`; configuration `User-level files are keyed by owner/repo`; payload `User-scope core, formula and rendered roots`, `Installed core references are absolute outside the source repository`, `User-level overlays with opt-in append and override modes`, `The payload and user renders carry the context-* suite and frontier-research-update` | IT-ISO-06 |
| cli `activate in a consumer repository and outside any repository`, `Offline lotan tiers resolve resolves the detected scope's ladder`, `User-scope installs publish inlined agy and Pi persona agents with absolute references`, `User-scope lotan install publishes supervisor skills for agy` (MODIFIED); configuration `Lifecycle UX table fields and layering` (MODIFIED); tiers `The tier ladder composes core, user and committed layers`, `Split-root and four-layer Antigravity (agy-tiers.toml) resolution`; payload `Overlay agy agents are installed per repository under namespaced names` | IT-THR-02 |
| cli `The tracker commit follows the user-level tracker identity and the bd metadata database`, `A failed or contradicting tracker probe halts a claim under the resolved identity`; configuration `Tracker identity comes from user-level layers and bd metadata` | IT-COND-06 |
| worker `Consumer worker panes run on the user-level asset roots`, `Prompt fingerprints watch the resolved core, including Research` | IT-COND-01 (spawned-pane env and `prompt_fingerprint` assertions added in `cli-scope-commands`) |
| harness `Lotan offers the rendered skill suite outside the source repository`, `Canonical and user-overlay persona delegation parity` | `.agents/spec-waivers.toml`: verified by `.lotan/harness/lotan/test/{skill-discovery,reviewer-routing}.test.ts`, outside `test_globs` until legacy-spec-coverage-backfill widens them |
| configuration `One-time user-layout migration` | waiver `meta-or-one-time-migration` (unit tests in `internal/install/migrate_test.go`) |

REMOVED requirements lose their SpecRefs in the packages that remove the behavior, so `go:it:audit` stays green both before and after archive. The archive step also sweeps the remaining stale mentions of `user-assets` paths, `--user`, stealth and `~/.lotan/repos/<key>/{lifecycle,tiers,overlay}` in `openspec/specs/lotan/{cli,configuration,payload,tiers,worker,harness}/spec.md`, and records the later delta in `openspec/specs/lotan/README.md`.
