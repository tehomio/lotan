# Tasks: User scope is the default install (`user-scope-default-install`)

The packages in each wave are file-disjoint. Every package passes `mise run go:test`, `mise run go:lint` and `mise run go:test:it` (plus `go:it:audit` when it touches `internal/itest`) with only its `depends_on` merged. A package that changes an existing behavior updates the existing tests it breaks, and deletes the code it makes dead.

Critical path (7 packages): `layout-identity` → `config-user-layers` → `roots-and-runtime` | `render-overlay-lifecycle` → `user-install-and-render` → `cli-scope-commands` → `retire-repo-mode` → `docs-user-scope`.

Only one package edits `.lotan/skills/`: `skill-text-drop-user-flag`, which carries the mandatory `lotan skill eval` (AGENTS.md). No package edits `.lotan/workflows/` or `.beads/formulas/`.

## Checklist

- [ ] 1.1 layout-identity
- [ ] 1.2 core-ref-rewrite
- [ ] 1.3 overlay-user-layers
- [ ] 1.4 prompt-defaults
- [ ] 1.5 pi-extension-full-suite
- [ ] 1.6 blast-radius-user-layer
- [ ] 1.7 skill-text-drop-user-flag (mandatory skill eval)
- [ ] 2.1 config-user-layers
- [ ] 3.1 tracker-identity-user-level
- [ ] 3.2 roots-and-runtime
- [ ] 3.3 render-overlay-lifecycle
- [ ] 4.1 user-install-and-render
- [ ] 4.2 lotan-repo-tracker-files
- [ ] 5.1 cli-scope-commands
- [ ] 6.1 retire-repo-mode
- [ ] 7.1 docs-user-scope
- [ ] 8.1 archive step (rebind journals, waivers, stale-mention sweep, README registry)

## Packages

```yaml
packages:
  # ---- Wave 1: foundations (7 parallel, file-disjoint) ----
  - id: layout-identity
    title: Owner/repo key, source detection and user layer dirs in config.Layout
    owner: senior-engineer
    depends_on: []
    files:
      - internal/config/layout.go
      - internal/config/layout_test.go
      - internal/config/repoident.go
      - internal/config/repoident_test.go
      - internal/repos/repos.go
      - internal/repos/repos_test.go
    spec: |
      Add config.ParseRemote(url) (host, owner, repo string, ok bool). It accepts scp-like,
      ssh://, git://, http(s):// URLs, strips the port and a trailing .git, lowercases, and
      refuses local paths, non-2-segment paths, and segments that fail
      ^[a-z0-9][a-z0-9._-]{0,99}$ or equal "." / "..".
      repos.ParseOriginOwnerRepo delegates to it, keeping its signature and output.
      ResolveLayout adds one git call (`git config --get-regexp
      '^remote\.(origin|upstream)\.url$'` in the root, through runLayoutGit) and fills the new fields:
        OwnerRepoKey: "<owner>/<repo>" for github.com, "<host>/<owner>/<repo>" otherwise
          (origin only); "" when origin is missing or unusable.
        LotanSource: regular file internal/payload/gen/main.go at RepoRoot AND
          origin or upstream is github.com tehomio/lotan.
        UserLayerDir = <private root>/overlay
        RepoLayerDir = <private root>/overlay/repos/<OwnerRepoKey, else RepoKey>
        UserCoreRoot = <private root>/user-assets
        UserRenderedRoot = <UserCoreRoot>/rendered
        FormulasDir = <home>/.beads/formulas
      Export IsLotanSource(Layout) bool. Add UserLayout(home) for out-of-repo callers (the
      user fields only). Purely additive: no caller changes.
    acceptance_tests: |
      Table tests: case folding, ssh/https/scp forms, a non-github host getting a host
      segment, a port stripped, traversal and unsafe segments falling back to RepoKey, no origin.
      Source detection: true for marker + origin tehomio/lotan; true for a fork with
      upstream tehomio/lotan; true in a linked worktree; false for a forged marker with
      another or local origin; false for the remote without the marker.
      `go test ./internal/config ./internal/repos` passes.

  - id: core-ref-rewrite
    title: Install-time absolute rewrite of repo-relative core references
    owner: senior-engineer
    depends_on: []
    files:
      - internal/install/rewrite.go
      - internal/install/rewrite_test.go
    spec: |
      Add install.RewriteCoreRefs(entries []archive.Entry, coreRoot string) ([]archive.Entry, error).
      Rewritten entries:
        - .md under .lotan/skills/, .lotan/workflows/, .lotan/personas/ (including subdirs)
        - .beads/formulas/*.formula.toml
        - .lotan/harness/pi/agents/lotan/*.md and .lotan/harness/gemini/plugins/lotan/agents/*.md
      In each, every token matching (\.\./)*\.lotan/[A-Za-z0-9._/-]+ whose path (trailing
      ".,:;)" trimmed) names a payload FILE exactly in entries becomes
      <coreRoot>/.lotan/<path>.
      Not rewritten: directory-only mentions, placeholder forms (a token followed by
      '<', '{', '*' or '$'), scripts and every other entry.
      A coreRoot failing ^/[A-Za-z0-9._/@+-]+$ returns an error naming it. Deterministic,
      no I/O. Not wired yet.
    acceptance_tests: |
      Unit tests over the real payload (payload.Entries):
        - every rewritten reference names an existing <coreRoot>/.lotan file
        - `.lotan/skills/<name>.md` and bare `.lotan/` are untouched
        - Python sources are byte-identical
        - a coreRoot with a space or `$` is refused
        - rewriting twice equals rewriting once

  - id: overlay-user-layers
    title: Two user overlay layers with reserved root entries and per-repo deploy
    owner: mid-engineer
    depends_on: []
    files:
      - internal/overlay/layers.go
      - internal/overlay/overlay.go
      - internal/overlay/overlay_test.go
    spec: |
      Add overlay.UserLayers(userDir, repoDir string) []LayerSpec, rooted at the directories
      themselves, with layer names "global" and "repo-user".
      Discovery skips these root entries of a user layer: repos/, config.toml,
      lifecycle.toml, tiers.toml, agy-tiers.toml, blast-radius.toml.
      deploy/ is allowed only in "repo-user".
      Keep Layers() until render-overlay-lifecycle migrates its callers.
    acceptance_tests: |
      LoadLayered over UserLayers:
        - ignores reserved entries
        - composes append/override in global -> repo-user order
        - refuses deploy/ in the global layer
        - accepts deploy/ in repo-user (HasDeploy true)
        - refuses a symlinked layer root

  - id: prompt-defaults
    title: Fix built-in prompt defaults and the acceptance grants sentence
    owner: junior-engineer
    depends_on: []
    files:
      - internal/config/types.go
      - internal/prompts/prompts_test.go
      - internal/cli/testdata/golden/TestConfigGolden/
    spec: |
      DefaultPrompts:
        Supervisor = [.lotan/skills/lotan-scheduler.md, .lotan/skills/lotan-drain.md]
        Worker = [.lotan/workflows/lotan-build.md, .lotan/skills/lotan-research.md,
                  .beads/formulas/lotan-build.formula.toml,
                  .beads/formulas/lotan-build-direct.formula.toml,
                  .beads/formulas/lotan-research.formula.toml]
      AcceptanceGrantsSentence: replace "follow .lotan/workflows/lotan-epic-acceptance.md"
      with "follow the lotan-epic-acceptance workflow skill".
      Regenerate the TestConfigGolden goldens (`go test ./internal/cli -run TestConfigGolden -update`).
    acceptance_tests: |
      prompts tests: on a checkout carrying the payload, editing .lotan/skills/lotan-research.md
      or .lotan/skills/lotan-drain.md moves the worker / supervisor fingerprint.
      `go test ./internal/config ./internal/prompts ./internal/cli` passes.

  - id: pi-extension-full-suite
    title: Lotan Pi extension offers the rendered suite and registers overlay personas
    owner: mid-engineer
    depends_on: []
    files:
      - .lotan/harness/lotan/src/skill-discovery.ts
      - .lotan/harness/lotan/src/reviewer-routing.ts
      - .lotan/harness/lotan/src/lookups.ts
      - .lotan/harness/lotan/test/skill-discovery.test.ts
      - .lotan/harness/lotan/test/reviewer-routing.test.ts
    spec: |
      skill-discovery.ts, resources_discover (async):
        - return undefined when LOTAN_RENDERED_ROOT is set, or when cwd is inside the
          source repository (existing inRepoScope markers).
        - otherwise run `lotan --repo <cwd> config --paths` (argv-only, 2000 ms, through
          lookups.ts) and offer [<rendered_root>/.agents/skills] when it is a directory;
          else offer ~/.lotan/user-assets/rendered/.agents/skills when present.
        - delete LIFECYCLE_SKILLS, privateWrapperPath and the pi-resources validation.
      reviewer-routing.ts:
        - delete the LOTAN_STEALTH and <cwd>/.agents/overlay/overlay.toml reads.
        - take overlay personas from <rendered>/.agents/agents/*.md (rendered =
          LOTAN_RENDERED_ROOT, else the config --paths lookup) that are not core personas.
        - register each as a runtime agent through pi-subagents:runtime-agent-register:v1,
          with model/thinking from <rendered>/.pi/settings.json subagents.agentOverrides.
        - add <rendered>/.agents/agy-agents to the agy lookup.
        - launch.mjs lookup adds $LOTAN_ASSETS_ROOT and ~/.lotan/user-assets ahead of ~/.lotan.
      Never throw; a failed lookup degrades to the user rendered root.
    acceptance_tests: |
      `npm --prefix .lotan/harness/lotan test` passes with stubbed runner and fs. Cases:
        - in the source repo nothing is offered
        - with LOTAN_RENDERED_ROOT nothing is offered
        - in a consumer, the config --paths rendered root is offered
        - on lookup failure the user rendered root is offered
        - a rendered overlay persona is registered once with its settings model
        - LOTAN_STEALTH has no effect

  - id: blast-radius-user-layer
    title: blast_radius.py reads per-repo patterns from the user layer
    owner: junior-engineer
    depends_on: []
    files:
      - .lotan/scripts/blast_radius.py
    spec: |
      load_rules: replace the committed <repo>/.agents/blast-radius.toml read with
        <repo_layer_dir>/blast-radius.toml from `lotan --repo <repo> config --paths`
        (key repo_layer_dir), and also read <user_layer_dir>/blast-radius.toml.
      When those keys are absent (older lotan), keep the local_config-parent fallback.
      Update the module docstring. Always exits 0.
    acceptance_tests: |
      `python3 -m py_compile .lotan/scripts/blast_radius.py`. A scripted check with a stub
      `lotan` on PATH printing repo_layer_dir shows a pattern there marks a file dangerous,
      while a committed .agents/blast-radius.toml pattern does not.

  - id: skill-text-drop-user-flag
    title: Drop the removed --user flag from four skill sources
    owner: junior-engineer
    depends_on: []
    files:
      - .lotan/skills/lotan-skill-author.md
      - .lotan/skills/lotan-persona-author.md
      - .lotan/skills/lotan-context-author.md
      - .lotan/skills/lotan-video.md
    spec: |
      Remove only the "(`--user` for a home install)" / "with `--user` for the home install"
      parentheticals (lotan-skill-author.md:56, lotan-persona-author.md:36,
      lotan-context-author.md:38, lotan-video.md:58). Keep the frontmatter unchanged.
      Run `mise run go:adapters:render`, `mise run go:skills:lint` and the mandatory eval:
      `lotan skill eval prepare --affected origin/main`, then `run --plan <dir>
      --approve-model-run --parallel 4 --max-cost-usd 10`, then `score --plan <dir> --json`.
    acceptance_tests: |
      `mise run go:skills:lint` and `mise run go:adapters:check` pass. The eval score report
      passes and is attached to the PR.

  # ---- Wave 2 ----
  - id: config-user-layers
    title: Config layers under ~/.lotan/overlay, layout-driven lifecycle/tier options, misplaced-table warnings
    owner: senior-engineer
    depends_on: [layout-identity, prompt-defaults]
    files:
      - internal/config/load.go
      - internal/config/load_test.go
      - internal/config/lifecycle.go
      - internal/config/tiers.go
      - internal/config/tiers_test.go
      - internal/config/enterprise.go
      - internal/config/enterprise_test.go
      - internal/config/decode.go
      - internal/cli/status_lifecycle_test.go
      - internal/cli/testdata/golden/TestConfigGolden/
    spec: |
      Layout.layers order:
        <UserLayerDir>/config.toml (user-global kind)
        ~/.lotan/config.toml
        committed .agents/lotan.toml
        <RepoLayerDir>/config.toml (home kind: the same private-file rule and trust as the
          home-local layer)
        <RepoDir>/config.toml
        $LOTAN_CONFIG
        --config
      LayerPaths and `config --paths` local_config are unchanged.
      LifecycleOptions and TierLoadOptions take values from Layout:
        CoreRoot = RepoRoot when LotanSource, else UserCoreRoot
        GlobalDir = UserLayerDir
        RepoHomeDir = RepoLayerDir
        RepoRoot = the checkout
      Keep explicit [repo] mode = "stealth" dropping the committed layer until
      retire-repo-mode, so IT-TRUST-02 stays green.
      Misplaced lifecycle tables: one warning per layer (retiredKeyWarnings writer) for any
      top-level quality_gates, prepare, terminal_gate, handoff, deploy_adapter,
      security_trigger, package_owners, review, hooks, release, acceptance, spec_tests,
      architecture or ux table in a config layer, naming the table and lifecycle.toml.
      Never a load error.
      Move every test fixture that wrote ~/.lotan/{lifecycle,tiers}.toml or
      ~/.lotan/repos/<key>/{lifecycle,tiers}.toml to the new layer dirs. Regenerate goldens.
    acceptance_tests: |
      Unit tests:
        - a key set in each of the six file layers wins in the order above
        - <RepoLayerDir>/config.toml is refused when symlinked or not private
        - an allowlisted committed key still overrides the user layers
        - [ux] in .agents/lotan.toml warns once and loads
        - LifecycleOptions/TierLoadOptions read the user layer dirs and the source checkout
          core for a LotanSource layout

  # ---- Wave 3 (3 parallel, file-disjoint) ----
  - id: tracker-identity-user-level
    title: Tracker identity from user layers and .beads/metadata.json
    owner: senior-engineer
    depends_on: [config-user-layers]
    files:
      - internal/config/tracker_identity.go
      - internal/config/tracker_identity_test.go
      - internal/config/load.go
      - internal/config/load_test.go
      - internal/config/enterprise.go
      - internal/config/types.go
      - internal/tracker/identity.go
      - internal/tracker/identity_test.go
      - internal/tracker/tracker.go
      - internal/cli/hub_worker.go
      - internal/cli/drain_hub.go
      - internal/itest/seam_conductor_test.go
      - internal/itest/seam_hub_test.go
      - internal/itest/live/seam_dolt_live_test.go
    spec: |
      ReadTrackerIdentity(repoRoot) resolves the identity as follows.
        Layers: the four user config layers, last setter per key wins.
        Shape: default "local"; a tracker dir under ~/.lotan is always local.
        server_host / server_port: required for shape "server".
        Database: dolt_database read from <TrackerDir>/.beads/metadata.json, falling back
          to the primary checkout's file (git common dir parent). With shape "server" and no
          file or key, the identity is invalid, naming the file.
      Committed tracker.shape, server_host and server_port, and server_database in any layer,
      are retired: warned once per layer and ignored (move them from committableKeys to the
      retired set).
      Delete reason identity-missing and refuseUncommittedTrackerIdentity /
      admitHomeTrackerIdentity / ReadCommittedTracker.
      tracker.CommitConfigured keeps its probe rules (mode, running, host, port, database).
      Messages name ~/.lotan/overlay/config.toml and .beads/metadata.json.
      IT-COND-06:
        - identity in ~/.lotan/overlay/config.toml plus a metadata.json fixture
        - a metadata-database mismatch reports server-mismatch
        - the default local shape replaces identity-missing
        - keep the "A failed or contradicting tracker probe halts a claim" SpecRef with
          `// itaudit:drift-reviewed=user-scope-default-install`
        - replace the three removed SpecRefs with Invariant "wiring:user-level-tracker-identity"
      hubLoop (seam_hub_test.go) and IT-LIVE-01 write the identity at user level plus
      .beads/metadata.json instead of a committed .agents/lotan.toml.
    acceptance_tests: |
      Identity matrix unit tests:
        - user default server with per-repo local
        - per-repo server override
        - metadata database used
        - missing metadata.json under server
        - committed keys warned and ignored
        - externalized tracker forced local
      `mise run go:test:it` (IT-COND-06, hub scenarios), `mise run go:it:audit` and
      `mise run go:test:it:live` (IT-LIVE-01) pass.

  - id: roots-and-runtime
    title: Consumer asset roots for workers, harness flags, sandbox binds and runtime resolvers
    owner: senior-engineer
    depends_on: [config-user-layers]
    files:
      - internal/assetroots/roots.go
      - internal/assetroots/roots_test.go
      - internal/harness/adapter.go
      - internal/harness/pi.go
      - internal/harness/claude.go
      - internal/harness/codex.go
      - internal/harness/adapter_test.go
      - internal/cli/worker_cmd.go
      - internal/cli/worker_cmd_test.go
      - internal/cli/worker_harness_env_test.go
      - internal/sandbox/sandbox.go
      - internal/sandbox/bwrap.go
      - internal/sandbox/seatbelt.go
      - internal/sandbox/sandbox_test.go
      - internal/scheduler/acceptance.go
      - internal/scheduler/acceptance_test.go
      - internal/scheduler/epiccloseout.go
      - internal/scheduler/epiccloseout_test.go
      - internal/scheduler/panemodel.go
      - internal/scheduler/panemodel_harness_test.go
      - internal/cli/fleet.go
      - internal/cli/tiers_report.go
      - internal/cli/tiers_report_test.go
      - internal/cli/supervisor_deploy_adapter.go
      - internal/cli/supervisor_deploy_adapter_test.go
      - internal/cli/supervisor_closeout_adapter.go
      - internal/cli/supervisor_run_cmd.go
      - internal/hubcmd/hubcmd.go
      - internal/hubcmd/hubcmd_test.go
    spec: |
      Roots (assetroots.Resolve(cfg, layout)):
        - Every non-LotanSource repository gets consumer roots:
            CoreRoot = UserCoreRoot, FormulasDir, RenderedRoot = <RepoDir>/rendered,
            TrackerDir = <RepoDir>/tracker only when the checkout has no .beads/ and
            <RepoDir>/tracker/.beads exists (init created it), else the checkout (today's
            auto rule, so un-onboarded Tier-1 repos keep their behavior),
            OpenSpecRoot = <checkout>/openspec, UserLayerDir, RepoLayerDir.
          Keep the Stealth field name (true for consumer) until retire-repo-mode.
        - A LotanSource repository gets the checkout for every root.
        - WorkerEnv drops LOTAN_STEALTH.
      Harness flags (stealthDir):
        - pass --skill / --add-dir / CODEX_HOME only for a rendered dir that exists.
      Sandbox (sandbox.Spec):
        - gains UserLayerDir and RepoLayerDir.
        - re-expose read-only, each only when it exists: CoreRoot, RenderedRoot, RepoLayerDir
          and <UserLayerDir>/{skills,workflows,personas,scripts} (bwrap --ro-bind-try;
          seatbelt allow-read).
        - token files and other repos' layer dirs stay masked.
      Resolvers:
        - scheduler acceptance/epiccloseout call config.LifecycleOptions (delete the
          stealth/Roots switch).
        - the panemodel fallback uses assetroots.Resolve.
        - hubcmd releaseResolver uses <home>/.lotan/overlay.
        - supervisor deploy/closeout adapters and supervisor_run_cmd resolve
          .lotan/scripts/*.py and .lotan/skills/lotan-supervisor.md under Roots.CoreRoot.
    acceptance_tests: |
      Unit tests:
        - consumer vs source vs forged-marker roots
        - WorkerEnv keys
        - pi/claude/codex flags absent when the rendered dir is missing and present when it exists
        - bwrap argv and seatbelt profile include the read-only binds and keep server.token
          and a sibling repo layer dir masked
        - acceptance/closeout read <RepoLayerDir>/lifecycle.toml
        - the deploy adapter runs blast_radius.py from CoreRoot in a checkout without .lotan
      `mise run go:test:it` passes unchanged.

  - id: render-overlay-lifecycle
    title: Render, tier, lifecycle and prompt consumers on the two user overlay layers
    owner: mid-engineer
    depends_on: [overlay-user-layers, config-user-layers]
    files:
      - internal/overlay/layers.go
      - internal/overlay/overlay_test.go
      - internal/adapters/overlay.go
      - internal/adapters/append_override_test.go
      - internal/tiers/load.go
      - internal/tiers/load_test.go
      - internal/tiers/overlay_test.go
      - internal/lifecycleconfig/owners.go
      - internal/lifecycleconfig/resolve.go
      - internal/lifecycleconfig/validate.go
      - internal/lifecycleconfig/resolve_test.go
      - internal/lifecycleconfig/layered_test.go
      - internal/prompts/prompts.go
      - internal/prompts/prompts_test.go
      - internal/prompts/references_test.go
      - internal/prompts/supervisor_skill_test.go
    spec: |
      Overlays:
        - Delete overlay.Layers.
        - RenderRepoLayered, tiers.LoadLayered and prompts use
          overlay.UserLayers(GlobalDir, RepoHomeDir). The committed .agents/overlay/ layer is
          gone; RepoOptions.Root only says whether a checkout render is requested.
      Lifecycle:
        - appendOverlayOwners reads the user overlay manifests.
        - deploy_adapter: validator accepts "deploy" or the legacy ".agents/overlay/deploy"
          (alias, warning). Effective value is the absolute <RepoHomeDir>/deploy, which must be
          a directory. Set in the Repo (committed) layer, it is warned and ignored.
      Prompts:
        - CoreRoot(cfg) = config layout core (source checkout or UserCoreRoot).
        - .beads/formulas/ patterns resolve under FormulasDir.
        - withCoreReferences also follows absolute references below CoreRoot.
    acceptance_tests: |
      Unit tests:
        - a per-repo append overlay composes into the rendered adapter
        - a committed .agents/overlay persona is not rendered or delegated
        - package owners come from a user overlay persona with package_owner
        - deploy_adapter "deploy" resolves to <RepoHomeDir>/deploy
        - deploy_adapter is refused when missing and ignored when committed
        - prompt fingerprints move on edits to ~/.lotan/user-assets/.lotan/skills/lotan-research.md
          and ~/.beads/formulas/lotan-research.formula.toml in a consumer

  # ---- Wave 4 (2 parallel, file-disjoint) ----
  - id: user-install-and-render
    title: User target on ~/.lotan/user-assets, consumer render, full rendered suite, migration
    owner: senior-engineer
    depends_on: [core-ref-rewrite, roots-and-runtime, render-overlay-lifecycle]
    files:
      - internal/install/scope.go
      - internal/install/scope_test.go
      - internal/install/scope_tiers_test.go
      - internal/install/expected_test.go
      - internal/install/harness.go
      - internal/install/harness_test.go
      - internal/install/verify.go
      - internal/install/verify_test.go
      - internal/install/verify_adapters.go
      - internal/install/verify_adapters_test.go
      - internal/install/legacy_retire.go
      - internal/install/legacy_retire_test.go
      - internal/install/repo_render.go
      - internal/install/repo_render_test.go
      - internal/install/migrate.go
      - internal/install/migrate_test.go
      - internal/adapters/skill.go
      - internal/adapters/skill_test.go
      - internal/activation/activate.go
      - internal/activation/check.go
      - internal/activation/user.go
      - internal/activation/user_test.go
      - internal/activation/stealth_test.go
    spec: |
      Targets:
        - install.ResolveTarget(layout): source -> repo Target (core-only render, no user
          overlay); otherwise the user Target, Root = UserCoreRoot, with .beads/formulas/
          paths split onto FormulasDir.
        - Keep IsPayloadSource as a wrapper over config.IsLotanSource until cli-scope-commands.
        - expectedEntries(user) applies RewriteCoreRefs(coreRoot = UserCoreRoot), so the user
          core, formulas and inlined harness agents are absolute. It also emits the user
          render: core + global overlay adapters under rendered/.
        - Delete RenderUserSkills, UserSkillWrapperPath and UserSkillWrapperPattern. Keep
          UserScopeSkills only for the lint preamble. verify still reports marker-bearing
          .lotan/pi-resources wrappers as obsolete, and init retires them.
      Consumer render (replaces InstallStealth; keep InstallStealth/StealthTarget as thin
      delegating wrappers so internal/cli still compiles; cli-scope-commands deletes them):
        - InstallRepoRender(roots, opts) renders core + both user layers into RenderedRoot,
          activates <RenderedRoot>/.pi/settings.json, and runs bd init only when TrackerDir
          is under ~/.lotan.
        - Writes sandbox auto/isolated keys to <RepoDir>/config.toml when unset; never writes
          [repo] mode or [tracker] shape.
        - A per-repo overlay formula is refused; global overlay formulas go to FormulasDir.
      Legacy home-root core: legacy_retire removes ~/.lotan/{adapters/*.toml,
      adapters/templates,personas,schemas,scripts,skills,workflows,pi-resources} files equal
      to a recorded payload or carrying the generated marker; verify reports the rest as
      legacy-user-core.
      Migration (MigrateUserLayout, idempotent, marker
      <RepoDir>/migrations/user-scope-default-install.done):
        - snapshot an existing ~/.lotan/overlay to
          ~/.lotan/migrations/user-scope-default-install/overlay.orig/ once.
        - copy, only when the destination is absent:
            ~/.lotan/{lifecycle,tiers,agy-tiers}.toml -> UserLayerDir
            <RepoDir>/{lifecycle,tiers,agy-tiers,blast-radius}.toml and <RepoDir>/overlay/** -> RepoLayerDir
        - one-time seed (see proposal), when the user layers set none:
            committed .agents/overlay/**, deploy_adapter -> RepoLayerDir/lifecycle.toml
              (value "deploy")
            .agents/blast-radius.toml -> RepoLayerDir
            committed [tracker] shape/server_host/server_port -> <RepoDir>/config.toml
        - never deletes a source file; reports every copy.
      Activation: ActivateUser and the rendered activation use UserCoreRoot and
      UserLayerDir. userCoreRoot no longer probes <home>.
    acceptance_tests: |
      Unit tests:
        - ExpectedEntries(user) bytes carry absolute refs; verify after install is clean; a
          hand-edited installed file is Modified
        - formulas land in FormulasDir
        - consumer render writes nothing under the checkout (tree compare)
        - a legacy home-root core is retired except a user-modified file, which is reported
        - migration copies forward, never overwrites, snapshots once, is idempotent, and
          seeds from committed files only when the user level is empty
        - an unsafe home path refuses with nothing written

  - id: lotan-repo-tracker-files
    title: Track tehomio/lotan's bd metadata and drop its committed tracker identity
    owner: junior-engineer
    depends_on: [tracker-identity-user-level]
    files:
      - .beads/metadata.json
      - .beads/.gitignore
      - .agents/lotan.toml
    spec: |
      Commit .beads/metadata.json: database, backend, dolt_mode, dolt_database "lotan",
      project_id copied from the primary checkout's untracked file. Do not add server mode,
      host or port (settled decision 7).
      Add .beads/.gitignore ignoring bd runtime files (.local_version, backup/, hooks/,
      interactions.jsonl, last-touched, *.db, proxieddb/), keeping formulas/ tracked.
      In .agents/lotan.toml [tracker], remove shape, server_host, server_port and
      server_database and their comment; keep commit_interval_seconds.
    acceptance_tests: |
      `mise exec -- go run ./cmd/lotan config` loads with no tracker warning.
      `git status --porcelain .beads` is clean after `bd ready` in a fresh worktree.
      `mise run repo:lint` passes.

  # ---- Wave 5 ----
  - id: cli-scope-commands
    title: init/update/verify/activate/tiers resolve by detected scope; drop --user, --stealth and the PR publisher
    owner: senior-engineer
    depends_on: [user-install-and-render, tracker-identity-user-level]
    files:
      - internal/cli/install_scope.go
      - internal/cli/install_scope_test.go
      - internal/cli/init_cmd.go
      - internal/cli/init_cmd_test.go
      - internal/cli/init_harness_test.go
      - internal/cli/init_plan_test.go
      - internal/cli/init_output_test.go
      - internal/cli/init_adapters_test.go
      - internal/cli/init_stealth.go
      - internal/cli/init_stealth_test.go
      - internal/cli/init_migration.go
      - internal/cli/conduct.go
      - internal/install/stealth.go
      - internal/install/stealth_test.go
      - internal/cli/update_cmd.go
      - internal/cli/update_cmd_test.go
      - internal/cli/update_adapters_test.go
      - internal/cli/update_harness_scope_test.go
      - internal/cli/verify_cmd.go
      - internal/cli/verify_cmd_test.go
      - internal/cli/verify_harness_scope_test.go
      - internal/cli/verify_payload_drift_test.go
      - internal/cli/verify_sandbox_test.go
      - internal/cli/verify_tiers.go
      - internal/cli/verify_tiers_test.go
      - internal/cli/activate_cmd.go
      - internal/cli/activate_cmd_test.go
      - internal/cli/tiers_cmd.go
      - internal/cli/tiers_cmd_test.go
      - internal/cli/release_watch.go
      - internal/cli/conduct_release_watch_test.go
      - internal/cli/config_cmd.go
      - internal/cli/config_cmd_test.go
      - internal/update/update.go
      - internal/update/watch.go
      - internal/update/watch_test.go
      - internal/update/publish.go
      - internal/update/publish_test.go
      - internal/install/overlay_formulas.go
      - internal/install/reconcile.go
      - internal/install/reconcile_test.go
      - internal/itest/seam_trust_test.go
      - internal/itest/seam_isolation_test.go
      - internal/itest/seam_throttle_test.go
      - internal/itest/seam_conductor_test.go
      - internal/itest/testdata/
    spec: |
      Flags: delete addScopeFlag. Register hidden --user and --stealth on init, update,
      verify, activate and tiers resolve. Either flag exits 2 with
      "--user/--stealth were removed; run `lotan <cmd>`" before any read.
      Delete init_stealth.go, init_stealth_test.go, install/stealth.go (+ test) and
      install.IsPayloadSource; release_watch uses config.IsLotanSource. conduct.go's
      unsandboxed warning applies to every consumer repository with backend "none".
      Command behavior follows design.md decision 9 table:
        init:
          - consumer: MigrateUserLayout -> user Install -> InstallRepoRender -> user Pi
            settings -> repos.Touch -> retire the untracked legacy repo-scope .lotan/,
            .beads/formulas/lotan-* and marker wrappers when no run is live (else report
            "deferred") -> telemetry.
          - outside a repo: user Install + user Pi settings.
          - source: today's repo scope.
        update / release watch:
          - targets = [user] plus [repo] for source only, then re-render each registered
            consumer whose RenderedRoot exists (update.Request.AfterReconcile hook).
          - a release-build loop runs the same before its first dispatch.
          - delete update/publish.go, publish_test.go, install.ReconcileLocal,
            ReconcileLocalInstalled and ReconcileInstalled.
        verify: the consumer findings of decision 9 (git ls-files based for committed
          leftovers), misplaced lifecycle tables (exit 1), unsandboxed-consumer warning.
        activate:
          - consumer: re-render <rendered>/.pi/settings.json + merge user bindings; a profile
            arg exits 2.
          - outside: user bindings.
          - source: activate <profile>.
        tiers resolve: delete LOTAN_STEALTH and user-assets probing; use the layout options.
        config --paths adds: scope, core_root, formulas_dir, rendered_root, user_layer_dir,
          repo_layer_dir, owner_repo_key.
      Integration journeys (design.md IT Impact):
        - IT-TRUST-02 rewritten to consumer zero-commit onboarding, binding
          Invariant "isolation:consumer-zero-commit"; delete its stealth fixtures.
        - IT-ISO-06 run in a consumer repo; drop the Three-layer SpecRef.
        - IT-THR-02 sub-journeys without --user / LOTAN_STEALTH; drop the Three-layer SpecRef.
        - IT-COND-01 asserts the spawned pane env carries LOTAN_ASSETS_ROOT and
          LOTAN_RENDERED_ROOT, and that editing the installed lotan-research.md moves
          the next spawn's prompt_fingerprint
          (`// itaudit:drift-reviewed=user-scope-default-install`).
    acceptance_tests: |
      `mise run go:test`, `mise run go:test:it` (Tier-1 count unchanged) and
      `mise run go:it:audit` pass.
      Cases:
        - `lotan init --user` / `--stealth` / `verify --user` exit 2 naming the plain command
        - consumer `init --yes` leaves HEAD, `git ls-files` and `git status --porcelain`
          unchanged, and a forged marker stays consumer
        - from a linked worktree without .lotan/, every .lotan/ path in the installed
          lotan-build formula exists
        - verify lists committed .agents/overlay/, marker wrappers and [ux] in lotan.toml
        - update never runs gh or pushes

  # ---- Wave 6 ----
  - id: retire-repo-mode
    title: Retire [repo] mode, stealth names and remaining shims
    owner: mid-engineer
    depends_on: [cli-scope-commands]
    files:
      - internal/config/stealth.go
      - internal/config/stealth_test.go
      - internal/config/tiers.go
      - internal/config/types.go
      - internal/config/enterprise.go
      - internal/config/load.go
      - internal/config/load_test.go
      - internal/assetroots/roots.go
      - internal/assetroots/roots_test.go
      - internal/harness/adapter.go
      - internal/activation/activate.go
      - internal/prompts/prompts.go
    spec: |
      Delete config.LoadStealth, localRepoMode*, stealthLayers*, IsStealth, RepoModeAuto,
      RepoModeStealth, RepoModeCommitted and UserAssetsDir (callers use Layout fields).
      The [repo] table becomes a retired key: warned once per layer, ignored, never refused.
      Rename Roots.Stealth to Roots.Scope (source|consumer|user), stealthDir to renderedDir,
      and ActivateStealth to ActivateRendered.
      `go vet` and `deadcode` (mise run go:lint) report nothing new.
    acceptance_tests: |
      `mise run go:test`, `mise run go:lint` and `mise run go:test:it` pass. A config layer
      with [repo] mode = "stealth" loads with one warning and the committed layer is read.

  # ---- Wave 7 ----
  - id: docs-user-scope
    title: Document user-scope default install, layers, migration and upgrade order
    owner: mid-engineer
    depends_on: [cli-scope-commands, retire-repo-mode, pi-extension-full-suite, blast-radius-user-layer, lotan-repo-tracker-files]
    files:
      - docs/scheduler.md
      - docs/scheduler-enterprise.md
      - docs/scheduler-payload.md
      - docs/agent-tooling.md
      - docs/scheduler-configuration-zellij-1.md
      - docs/scheduler-safety-resources-2.md
      - docs/scheduler-safety-resources-3.md
      - docs/scheduler-lifecycle-selection.md
      - docs/scheduler-drains.md
      - docs/scheduler-checkout-refresh.md
      - .agents/docs/reference/scheduler-cli.md
      - .agents/docs/gotchas/scheduler.md
      - ARCHITECTURE.md
    spec: |
      Replace the --user, --stealth, [repo] mode, user-assets-vs-home and committed-overlay
      text with:
        - the scope table and the layer list/precedence (design.md decisions 4 and 9)
        - owner/repo keys and the tracker identity sources
        - the consumer zero-commit onboarding
        - the one-time migration and seed
        - the in-place upgrade order and rollback (decision 10)
        - the dotfiles backup of ~/.lotan/overlay
    acceptance_tests: |
      `mise run go:context:lint` and `mise run repo:lint` pass. No doc names `init --user`,
      `--stealth` or `[repo] mode` except as removed.

consolidation_docs:
  - openspec/specs/lotan/README.md
requires_deploy: false
```

## Archive step (consolidation, after the epic merges)

Apply the deltas, then:

- rebind IT-TRUST-02, IT-ISO-06, IT-THR-02, IT-COND-06 and IT-COND-01 to the canonical titles in design.md "`[spec_tests]` binding plan";
- add the two harness waivers and the migration waiver to `.agents/spec-waivers.toml`;
- sweep the stale path mentions listed in design.md;
- record the later delta for cli, configuration, payload, harness, tiers and worker in `openspec/specs/lotan/README.md`.

## External rollout (after the lotan release; beads in each repository's own tracker, not children of this epic)

Verified read-only on 2026-12-22. Order: dotfiles, then zaphon (a, b), then tevel (a, b). Each consumer PR (a) merges only once no run spawned before the upgrade is live.

1. **dotfiles** (`/home/aaron/projects/dotfiles`, the private dotfiles repo):
   - **Rename** `--personal-pi` to `--personal`. The old flag errors. `DOTFILES_PERSONAL_PI` becomes `DOTFILES_PERSONAL`.
     - Files: `init.sh`, `work_init.sh`, `README.md`, `installs/ai.sh`, `installs/pi.sh`, `scripts/bootstrap-hooks.sh`, `scripts/update.sh`, `tests/bootstrap_test.sh`.
   - **Add** a tracked `lotan/overlay/` tree, copied only under `--personal` by a new `installs/lotan.sh` (dirs `0700`, files `0600`, into `~/.lotan/overlay/`, after `lotan` is installed). It holds:
     - `config.toml`: `[usage] auth_keys`, `[tracker] shape = "server"`, `server_host`, `server_port`.
     - `repos/tehomio/tevel/lifecycle.toml`: `deploy_adapter = "deploy"`, `[quality_gates]`, `[terminal_gate]`, `[handoff]`.
     - `repos/tehomio/tevel/overlay.toml`
     - `repos/tehomio/tevel/personas/infra-devops-engineer.md`
     - `repos/tehomio/tevel/deploy/{adapter.toml,execute.md,preflight.md,rollout.md}`
     - `repos/tehomio/tevel/blast-radius.toml`
     - `repos/tehomio/zaphon/` only if it needs user settings.
   - The `personal` dotfile group is unchanged.
2. **zaphon PR (a), removal.**
   - **Delete:**
     - `.agents/lotan.toml`
     - `.agents/agents.json`
     - `.agents/agents/*.md` (17)
     - `.agents/agy-agents/*.md` (18)
     - `.agents/skills/lotan-*/` (46)
     - `.agents/skills/docs-arch-*/` (4)
     - `.pi/settings.json`
     - `.pi/persona-profiles/claude.json`
   - **`.gitignore`:** delete the materialized-asset block (`/.lotan/`, `/.beads/formulas/lotan-*`, `mol-lotan-*`, `/.shachar/`, `shachar-*`), `/.scheduler/` and the Build/claim-replication scratch rules.
   - **Add** `.agents/lifecycle.toml` holding only `[ux]`, moved from `lotan.toml`.
   - **`AGENTS.md`:** remove the `shachar` scheduler mention (line 9) and the `.agents/scheduler.toml` `[tracker]` reference in "Beads".
   - **Keep:** `.beads/{.gitignore,config.yaml,metadata.json}`, `.agents/docs/**`, `docs/tehomio.md` and `docs/zaphon.md` (alerts feed API).
3. **zaphon PR (b), review.** Rewrite `AGENTS.md` and `.agents/docs/README.md` without Lotan workflow text. Review `docs/architecture.md:677` and `.config/mise/conf.d/rust.toml:135` (`lotan-ux-verify` mention).
4. **tevel PR (a), removal.**
   - **Delete:**
     - `.agents/lotan.toml`
     - `.agents/agents.json`
     - `.agents/agents/*.md` (18)
     - `.agents/agy-agents/*.md` (19)
     - `.agents/skills/lotan-*/` (46)
     - `.agents/skills/docs-arch-*/` (4)
     - `.agents/overlay/{overlay.toml,personas/infra-devops-engineer.md,deploy/adapter.toml,deploy/execute.md,deploy/preflight.md,deploy/rollout.md}`
     - `.agents/blast-radius.toml`
     - `.agents/instruction-budget.toml` and `.agents/persona-standards.toml`, if Lotan-only
     - `.pi/settings.json`
     - `.pi/persona-profiles/claude.json`
     - `.config/mise/conf.d/scheduler.toml` (`sched:*` tasks)
     - `docs/scheduler.md`
     - Lotan sections of `docs/agent-tooling.md` and `docs/antigravity.md`
   - **Trim** `.agents/lifecycle.toml` to `[architecture]` and `[architecture.miro]`.
   - **`.gitignore`:** delete lines 86–116 (scheduler state, Build scratch, materialized assets).
   - **`.config/mise/scripts/init.sh`:** step 7 becomes `lotan init --yes` and `lotan verify`.
   - **Also:** the `.config/mise/conf.d/main.toml:72` description, and the `.config/mise/conf.d/beads.toml:35` comment naming `.agents/lotan.toml [tracker]`.
   - **Keep:** lotan-server infra, `docs/runbooks/lotan-hub-dispatch.md`, `.beads/*`, `.pi/prompts/opsx-*`, `.agents/skills/{beads,openspec-*}`, `.agents/skills/.openspec-target`, `.agents/README.md`, `.agents/docs/**`.
5. **tevel PR (b), review.** Rewrite `AGENTS.md`, `.agents/README.md`, `.agents/docs/**` (57 files), the `openspec-*` and `beads` skills, and `.config/mise/conf.d/beads-metrics.toml` comments, keeping repository rules without Lotan.
