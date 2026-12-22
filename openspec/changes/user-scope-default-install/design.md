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
   - **Skills.** Both rendered roots carry the full suite with absolute pointers. Scheduler panes keep `pi --skill <rendered>/.agents/skills`, passed only when the directory exists. Interactive Pi sessions get skills from the Lotan extension's `resources_discover`, which runs `lotan --repo <cwd> config --paths` (2 s budget) and offers `rendered_root/.agents/skills`, falling back to the user rendered root. To avoid duplicates, the extension offers nothing when `LOTAN_RENDERED_ROOT` is set (the pane already has `--skill`) or inside the source repository (stock Pi discovers its committed `.agents/skills`). The private `pi-resources` wrappers, `LIFECYCLE_SKILLS` and `RenderUserSkills` are deleted.
   - **Personas.** Core personas stay inlined user agents under `$PI_CODING_AGENT_DIR/agents/lotan/`. Global and per-repo overlay personas are registered by the extension at `session_start` through `pi-subagents:runtime-agent-register:v1`, from `<rendered>/.agents/agents/*.md`, with model and thinking from `<rendered>/.pi/settings.json`. agy overlay personas resolve from `<rendered>/.agents/agy-agents/`.
   - **Claude and Codex panes** keep `--add-dir <rendered>/.claude` and `CODEX_HOME=<rendered>/.codex` for every consumer pane.
   - **Settings.** `<rendered>/.pi/settings.json` drives the scheduler's pane model and reviewer routing. `~/.pi/agent/settings.json` gets the user-ladder subagent bindings, because pi-subagents reads only user and project settings.
7. **`deploy_adapter`** is local-only, set in user lifecycle layers. Its value is `"deploy"`; the legacy `".agents/overlay/deploy"` is accepted as an alias with a warning. It resolves to the absolute `<RepoLayerDir>/deploy`, which must be a directory. `deploy/` is allowed only in the per-repo user overlay. A committed `deploy_adapter` is warned about and ignored. `appendOverlayOwners` reads the user overlay manifests.
8. **Tracker identity.**
   - **Shape, host and port** come from the config user layers. The built-in default shape is `local`; a per-repo user `shape = "local"` opts out of a server default. A tracker kept under `~/.lotan` is always local.
   - **Database** is `dolt_database` from `<TrackerDir>/.beads/metadata.json`, falling back to the primary checkout's file. A server shape without it is `identity-invalid`, naming the file.
   - **Probe check.** The probe must match mode, `running`, host, port **and** database. tevel and zaphon share one server, so the database check catches a `BEADS_DOLT_*` environment or `--database` pointing at the wrong repository. bd itself refuses a `project_id` mismatch.
   - **Retired keys.** Committed `shape`, `server_host` and `server_port`, and `server_database` in any layer, are retired: warned about once and ignored. The committed policy therefore stays loadable by older binaries.
   - **tehomio/lotan** commits its `.beads/metadata.json` and `.beads/.gitignore`, and drops the identity from `.agents/lotan.toml`.
9. **Commands by scope** (`--user`/`--stealth` exit 2 everywhere, naming the plain command):

   | Command | consumer repository | tehomio/lotan | outside a repository |
   | --- | --- | --- | --- |
   | `init` | migration, user core, formulas, user render plus Pi user settings, repo render plus `.pi/settings.json`, tracker (`bd init` under `~/.lotan` only without `.beads/`), sandbox keys in `repos/<hash>/config.toml`, registry touch, retire the untracked legacy `.lotan/` when no run is live; zero checkout writes | repo scope as today (core only, no user overlay rendered into the checkout) | user core, formulas, user render, Pi user settings |
   | `update` / release watch | binary, then user core, then re-render every registered consumer | binary, user core (repo scope skipped) | binary, user core, registered renders |
   | `verify` | user core, repo render, layers, sandbox, plus findings: committed `.lotan/**`, marker-bearing `.agents/{agents,agy-agents,skills}`, `.beads/formulas/lotan-*`, `.agents/overlay/`, Lotan keys in `.pi/settings.json`, non-allowlisted committed keys, misplaced lifecycle tables, legacy user core, unmigrated legacy layer files, per-repo overlay formulas | repo scope plus misplaced tables | user core |
   | `activate` | re-render repo `.pi/settings.json` and merge user Pi bindings; `<profile>` exits 2 | `activate <profile>` as today | merge user Pi bindings |
   | `tiers resolve` | user core + user layers + committed `.agents/*tiers.toml` | checkout core + layers | user core + `~/.lotan/overlay` |

   The asset-update PR publisher (`internal/update/publish.go`, `install.ReconcileLocal*`) has no remaining caller and is deleted.
10. **In-place upgrade.**
    1. The release watch swaps the binary and re-executes.
    2. At start, a release-build loop runs the migration, the user-core reconcile and its own render before the first dispatch. A failure warns on stderr and in `status`, and dispatch continues on whatever exists. Dev builds, including Tier-1, are unaffected.
    3. Nothing deletes a primary checkout's untracked `.lotan/` while a run is live, so in-flight worktrees keep their old pointers.
    4. The operator runs dotfiles `--personal`, then `lotan init --yes` in each repository.
    5. A consumer's PR (a) merges only once no run spawned before the upgrade is live.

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
- `internal/overlay`: `UserLayers(userDir, repoDir string) []LayerSpec` replaces `Layers`.
- `internal/install`
  - `ResolveTarget(Layout) (Target, error)`. A user `Target` carries `FormulasDir`. `.beads/formulas/` paths split onto it.
  - `RewriteCoreRefs`
  - `InstallRepoRender(Roots, Options)` replaces `InstallStealth`.
  - `MigrateUserLayout(Layout) (MigrationReport, error)`
- `lotan config --paths` adds `scope`, `core_root`, `formulas_dir`, `rendered_root`, `user_layer_dir`, `repo_layer_dir` and `owner_repo_key`. The extension and `blast_radius.py` read these.
- Retired configuration: the `[repo]` table (`mode`), committed `[tracker] shape|server_host|server_port`, and `server_database` in any layer. Each is warned about once and ignored.

## Failure modes

| Case | Handling |
| --- | --- |
| Forged source marker in a hostile repository | No `tehomio/lotan` remote, so the repository stays consumer and its `.lotan/` is never read. |
| Home path needs shell quoting | `init` and `update` refuse with exit 1, naming the path. Nothing is written. |
| User core missing or partial at pane spawn | `--skill` and read-only binds are added only for directories that exist. `status` and `verify` report missing assets. Panes behave as today. |
| Sandboxed pane | `CoreRoot`, `RenderedRoot`, `RepoLayerDir` and `~/.lotan/overlay/{skills,workflows,personas,scripts}` are re-exposed read-only when they exist. Tokens and other repositories' layer directories stay masked. |
| Overlay name collisions across repos | None: per-repo personas live only in that repository's rendered root and are registered per session. |
| Per-repo overlay formula | Refused at render and reported by `verify`. bd has no per-repository formula path outside the checkout. Global overlay formulas go to `~/.beads/formulas`. |
| Server shape, wrong database in env | `server-mismatch`, nothing committed, the claim halts. |
| Committed hostile `.agents/lotan.toml` key | Refused as today (fail closed, exit 2). Overlays, `.pi/settings.json` and the marker are ignored. |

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

- **Update `IT-TRUST-02`** (`seam_trust_test.go`): becomes consumer zero-commit onboarding with plain `lotan init --yes`. Hostile committed `.agents/overlay/`, `.pi/settings.json` and a forged `internal/payload/gen/main.go` are ignored. An allowlisted committed key is honored. `HEAD`, the tree and `git status` are unchanged. `verify` reports the leftovers and a misplaced `[ux]`. `--stealth` and `--user` exit 2. Pre-archive binding: `Invariant: "isolation:consumer-zero-commit"`, dropping both stealth SpecRefs.
- **Update `IT-ISO-06`** (`seam_isolation_test.go`): install, verify and update the user core in a consumer repository.
  - Every `.lotan/` path named by the installed `lotan-build` formula and workflow resolves from a linked worktree without `.lotan/`.
  - A per-repo append overlay under `~/.lotan/overlay/repos/<key>/` reaches the rendered adapter.
  - Drop the "Three-layer overlays" SpecRef and keep the other four.
- **Update `IT-THR-02`** (`seam_throttle_test.go`): `thrUserScopeAgents` runs `init`, `verify` and `activate` outside a repository without `--user`. `thrWorktreeTiersResolve` resolves from the user core plus the worktree's committed `.agents/agy-tiers.toml`, ignoring `.agents/overlay/`, and the `LOTAN_STEALTH` leg is deleted. Drop the "Three-layer overlays" SpecRef.
- **Update `IT-COND-06`** (`seam_conductor_test.go`): the identity comes from `~/.lotan/overlay/config.toml` plus `.beads/metadata.json`. A metadata database mismatch is `server-mismatch`, and the default local shape replaces `identity-missing`. Keep the "A failed or contradicting tracker probe halts a claim" SpecRef with `// itaudit:drift-reviewed=user-scope-default-install`. Replace the three removed SpecRefs with `Invariant: "wiring:user-level-tracker-identity"`.
- **Update `IT-COND-01`** (`seam_conductor_test.go`): the spawned consumer pane's environment carries `LOTAN_ASSETS_ROOT` and `LOTAN_RENDERED_ROOT`, and editing the installed `lotan-research.md` moves the next spawn's `prompt_fingerprint`. Its existing SpecRefs are unchanged.
- **Retire:** none.

## `[spec_tests]` binding plan

`[spec_tests]` uses `coverage_mode = "diff"` and `require_every_spec = true`, and `itaudit` indexes only canonical specs. Before archive, therefore, the four journeys above bind through `Invariant`, following the `IT-TRUST-04` and `drain-deploy-authorization` precedent. At archive, the consolidation step applies the deltas, then rebinds:

| Requirement (delta) | Bound by |
| --- | --- |
| cli `Lotan resolves one install scope per invocation`, `Plain lotan init onboards a consumer repository without writing to it`, `verify reports leftover committed Lotan assets and misplaced settings`, `Sandbox posture verification and unsandboxed consumer warnings`; configuration `Committed repository settings are optional allowlisted overrides and committed overlays are never read`, `Misplaced lifecycle tables in a configuration layer are reported`, `Home-scoped configuration and default state` (MODIFIED) | IT-TRUST-02 |
| cli `update and the release watch reconcile the user core and every registered consumer render`, `lotan config --paths reports the resolved asset roots`; configuration `User-level files are keyed by owner/repo`; payload `User-scope core, formula and rendered roots`, `Installed core references are absolute outside the source repository`, `User-level overlays with opt-in append and override modes`, `The payload and user renders carry the context-* suite and frontier-research-update` | IT-ISO-06 |
| cli `activate in a consumer repository and outside any repository`, `Offline lotan tiers resolve resolves the detected scope's ladder`, `User-scope installs publish inlined agy and Pi persona agents with absolute references`, `User-scope lotan install publishes supervisor skills for agy` (MODIFIED); configuration `Lifecycle UX table fields and layering` (MODIFIED); tiers `The tier ladder composes core, user and committed layers`, `Split-root and four-layer Antigravity (agy-tiers.toml) resolution` | IT-THR-02 |
| cli `The tracker commit follows the user-level tracker identity and the bd metadata database`, `A failed or contradicting tracker probe halts a claim under the resolved identity`; configuration `Tracker identity comes from user-level layers and bd metadata` | IT-COND-06 |
| worker `Consumer worker panes run on the user-level asset roots`, `Prompt fingerprints watch the resolved core, including Research` | IT-COND-01 (spawned-pane env and `prompt_fingerprint` assertions added in `cli-scope-commands`) |
| harness `Lotan offers the rendered skill suite outside the source repository`, `Canonical and user-overlay persona delegation parity` | `.agents/spec-waivers.toml`: verified by `.lotan/harness/lotan/test/{skill-discovery,reviewer-routing}.test.ts`, outside `test_globs` until legacy-spec-coverage-backfill widens them |
| configuration `One-time user-layout migration` | waiver `meta-or-one-time-migration` (unit tests in `internal/install/migrate_test.go`) |

REMOVED requirements lose their SpecRefs in the packages that remove the behavior, so `go:it:audit` stays green both before and after archive. The archive step also sweeps the remaining stale mentions of `user-assets` paths, `--user`, stealth and `~/.lotan/repos/<key>/{lifecycle,tiers,overlay}` in `openspec/specs/lotan/{cli,configuration,payload,tiers,worker,harness}/spec.md`, and records the later delta in `openspec/specs/lotan/README.md`.
