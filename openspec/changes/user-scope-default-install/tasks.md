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
    title: Lotan Pi extension offers the rendered suite, registers overlay personas safely, routes agy overlays
    owner: senior-engineer
    depends_on: []
    files:
      - .lotan/harness/lotan/src/skill-discovery.ts
      - .lotan/harness/lotan/src/reviewer-routing.ts
      - .lotan/harness/lotan/src/lookups.ts
      - .lotan/harness/lotan/test/skill-discovery.test.ts
      - .lotan/harness/lotan/test/reviewer-routing.test.ts
      - .lotan/scripts/antigravity_delegate/launch.mjs
    spec: |
      Shared lookup (lookups.ts): lotanPaths(cwd) runs `lotan --repo <cwd> --json config
      --paths` (argv-only, 2000 ms), cached per cwd, returning scope, rendered_root,
      owner_repo_key and repo_key (contract in design.md decision 6). Never throws.
      skill-discovery.ts, resources_discover (async):
        - return undefined when LOTAN_RENDERED_ROOT is set (the pane has --skill) or when
          the lookup says scope == "source". Delete REPO_MARKERS/inRepoScope. When the
          lookup fails, decide "source" only if `git -C <cwd> rev-parse --show-toplevel`
          holds a regular internal/payload/gen/main.go and `git config --get-regexp
          '^remote\.(origin|upstream)\.url$'` names github.com tehomio/lotan (bounded
          execFile); otherwise treat cwd as consumer/user.
        - consumer: offer each <rendered_root>/.agents/skills/<name> whose name is NOT
          already a project skill (<dir>/.agents/skills/<name>/SKILL.md for cwd and its
          ancestors up to the git toplevel, Pi's project rule), so no duplicate-skill
          warning is printed while a consumer still commits wrappers; the committed copy
          wins until that repo's PR (a).
        - user scope or lookup failure: same, from ~/.lotan/user-assets/rendered/.agents/skills.
        - delete LIFECYCLE_SKILLS, privateWrapperPath and the pi-resources validation.
      reviewer-routing.ts, overlay personas:
        - delete the LOTAN_STEALTH and <cwd>/.agents/overlay/overlay.toml reads.
        - overlay personas = <rendered>/.agents/agents/*.md (rendered = LOTAN_RENDERED_ROOT,
          else the lookup's rendered_root) whose name is not a core persona.
        - register each at session_start under the namespaced runtime name
          `lotan-ovl-<name>` (no aliases) via pi-subagents:runtime-agent-register:v1, with
          model/thinking from <rendered>/.pi/settings.json subagents.agentOverrides.<name>.
          Keep every registration handle; dispose all of them on a repeat session_start
          (before re-registering) and on session_shutdown.
        - never register a name that can throw: skip (one stderr line) when
          `lotan-ovl-<name>` is already a configured agent name anywhere pi-subagents
          looks: the nearest project root (nearest ancestor of cwd holding .pi or .agents,
          stopping at home; git toplevel when the project settings set
          subagents.projectRootResolution = "git-root") under .pi/agents/**/*.md and
          .agents/**/*.md, $PI_CODING_AGENT_DIR/agents/**/*.md, and every
          subagents.agentScanDirs root from user and project settings; also skip when the
          register result is missing or ok:false.
        - rewrite a `subagent` call whose agent is <name> (single, tasks[] and chain
          forms the extension already rewrites) to `lotan-ovl-<name>` when <name> is a
          registered overlay persona of this session; review personas keep the existing
          shachar-review-<provider>-<persona> routing, built from the rendered personas.
      reviewer-routing.ts, agy overlays (design.md decision 6):
        - for each overlay persona, agyName = `ovl-<h8>-<name>` where h8 = first 8 hex of
          sha256(owner_repo_key || repo_key); register lotan-agy-<name> only when
          ~/.gemini/config/plugins/lotan/agents/agy-<agyName>.md is readable, and launch it
          with launch.mjs <name> <session> <traceparent> <agyName>.
        - launch.mjs: optional 4th argument agyName matching ^ovl-[0-9a-f]{8}-[a-z0-9][a-z0-9-]*$;
          tier resolution keeps the persona (`lotan tiers resolve --agy <name>` in cwd);
          `agy --agent agy-<agyName>` when given, else agy-<persona>. launch.mjs lookup adds
          $LOTAN_ASSETS_ROOT and ~/.lotan/user-assets ahead of ~/.lotan.
      Never throw; a failed lookup degrades to the user rendered root and registers no
      overlay persona.
    acceptance_tests: |
      `npm --prefix .lotan/harness/lotan test` passes with stubbed runner and fs. Cases:
        - source scope (lookup and fallback) offers nothing
        - LOTAN_RENDERED_ROOT offers nothing
        - a consumer with a committed `.agents/skills/lotan-build/SKILL.md` gets every
          rendered skill except lotan-build
        - a consumer repo carrying a forged `.lotan/adapters/adapter.toml` still gets its
          rendered skills
        - lookup failure offers the user render
        - an overlay persona registers once as lotan-ovl-<name>; a repeat session_start
          disposes and re-registers; session_shutdown disposes
        - a configured `lotan-ovl-<name>` in a nested $PI_CODING_AGENT_DIR/agents/x/ dir or
          an agentScanDirs root skips registration
        - a committed project `.agents/agents/infra-devops-engineer.md` never makes a
          subagent call throw
        - lotan-agy-<name> passes the namespaced agyName to launch.mjs and is registered
          only in the session of the repo whose h8 matches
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
      - internal/itest/seam_conductor_test.go
      - internal/itest/seam_isolation_test.go
      - internal/itest/seam_throttle_test.go
      - internal/itest/seam_hub_test.go
      - internal/itest/live/seam_dolt_live_test.go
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
      Never a load error, so a new binary's reload preflight still accepts an old config.
      Move every unit-test fixture that wrote ~/.lotan/{lifecycle,tiers}.toml or
      ~/.lotan/repos/<key>/{lifecycle,tiers}.toml to the new layer dirs. Regenerate goldens.
      Tier-1 fixtures: Tier-1 repos have a local bare origin (consumer), so this package
      moves every core fixture the harness commits into the checkout to the user core
      root e.Home/.lotan/user-assets/.lotan/adapters/ instead:
        - seam_conductor_test.go newCondWorld (".lotan/adapters/lifecycle.toml", line 220)
          and the second writer at line 2372
        - seam_isolation_test.go isoWriteLifecycle (all callers, including isoSiblingRepo)
        - seam_throttle_test.go thrWorld repoFiles (.lotan/adapters/adapter.toml,
          thrTiersRepoPath) and useLadder; thrWorktreeTiersResolve's "primary" checkout
          (line 741) is left to cli-scope-commands
        - seam_hub_test.go line 534 and live/seam_dolt_live_test.go line 203
      With no .lotan/ in the checkout, today's assetroots auto rule also resolves the core
      to ~/.lotan/user-assets, so config and roots agree before roots-and-runtime lands.
    acceptance_tests: |
      Unit tests:
        - a key set in each of the six file layers wins in the order above
        - <RepoLayerDir>/config.toml is refused when symlinked or not private
        - an allowlisted committed key still overrides the user layers
        - [ux] in .agents/lotan.toml warns once and loads
        - LifecycleOptions/TierLoadOptions read the user layer dirs and the source checkout
          core for a LotanSource layout
      `mise run go:test:it` and `mise run go:test:it:live` pass with the moved fixtures
      (no `.lotan/` committed into any Tier-1 checkout).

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
      - internal/tracker/tracker_test.go
      - internal/tracker/bead_tracker_script_test.go
      - internal/scheduler/trackerphase_test.go
      - .lotan/scripts/bead_tracker.py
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
      Tracker.Identity() (the loaded-config view used by worker_cmd.go for the loopback
      sandbox port forward) needs only shape, server_host and server_port: the server
      shape no longer requires server_database, so the isolated-sandbox Dolt forward keeps
      working. resolveTrackerIdentity drops the server_database requirement; only
      ReadTrackerIdentity adds the metadata database.
      Committed tracker.shape, server_host and server_port, and server_database in any layer,
      are retired: warned once per layer and ignored (move them from committableKeys to the
      retired set).
      Delete reason identity-missing (tracker.go, its tests, trackerphase_test.go) and
      refuseUncommittedTrackerIdentity / admitHomeTrackerIdentity /
      judgeHomeTrackerIdentity / ReadCommittedTracker (callers: load.go, types.go).
      bead_tracker.py _verify_probe (the fallback when lotan is missing or too old) stops
      reading the committed policy's [tracker]: it reports not replicated with reason
      identity-unavailable and runs no probe (fail closed).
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
        - cfg.Tracker.Identity() is ok for a user-layer server shape without server_database,
          and worker_cmd sets spec.TrackerHostPort for a loopback host
        - bead_tracker.py without lotan reports identity-unavailable and runs no bd probe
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
      - internal/scheduler/paneorchestrator.go
      - internal/scheduler/paneorchestrator_test.go
      - internal/cli/fleet.go
      - internal/cli/tiers_report.go
      - internal/cli/tiers_report_test.go
      - internal/cli/bench_cmd.go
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
          Keep the Stealth (true for consumer) and SkipRepoLayer (always false now) field
          names; retire-repo-mode replaces them.
        - A LotanSource repository gets the checkout for every root.
        - WorkerEnv drops LOTAN_STEALTH.
      Harness flags (stealthDir):
        - Pi: one `--skill <rendered>/.agents/skills/<name>` per rendered skill whose
          <worktree>/.agents/skills/<name>/SKILL.md does not exist, so a consumer that still
          commits wrappers gets no duplicate-skill warning (the committed copy wins until
          its PR (a)); nothing when the rendered dir is missing.
        - Claude --add-dir and Codex CODEX_HOME only for a rendered dir that exists.
      Sandbox (sandbox.Spec):
        - gains UserLayerDir and RepoLayerDir.
        - re-expose read-only, each only when it exists: CoreRoot, RenderedRoot, RepoLayerDir
          and <UserLayerDir>/{skills,workflows,personas,scripts}, with the existing
          exists()-guarded --ro-bind pattern in bwrap.go (no --ro-bind-try) and seatbelt
          allow-read.
        - token files and other repos' layer dirs stay masked.
      Resolvers:
        - scheduler acceptance/epiccloseout call config.LifecycleOptions (delete the
          stealth/Roots switch).
        - paneorchestrator never falls back to the checkout's .pi/settings.json in a
          consumer (committed settings are never read); it reads the rendered settings,
          else the ladder.
        - the panemodel fallback uses assetroots.Resolve.
        - hubcmd releaseResolver uses <home>/.lotan/overlay.
        - bench_cmd `--tier` loads tiers.LoadLayered(config.TierLoadOptions(repo)) instead of
          tiers.Load(repo).
        - supervisor deploy/closeout adapters and supervisor_run_cmd resolve
          .lotan/scripts/*.py and .lotan/skills/lotan-supervisor.md under Roots.CoreRoot.
    acceptance_tests: |
      Unit tests:
        - consumer vs source vs forged-marker roots
        - WorkerEnv keys
        - pi --skill per skill, skipping names the worktree commits; claude/codex flags
          absent when the rendered dir is missing and present when it exists
        - bwrap argv and seatbelt profile include the read-only binds and keep server.token
          and a sibling repo layer dir masked
        - acceptance/closeout read <RepoLayerDir>/lifecycle.toml
        - a consumer with a committed .pi/settings.json binds the orchestrator from the
          rendered settings, never the committed file
        - the deploy adapter runs blast_radius.py from CoreRoot in a checkout without .lotan
      `mise run go:test:it` passes unchanged.

  - id: render-overlay-lifecycle
    title: Render, tier, lifecycle and prompt consumers on the two user overlay layers
    owner: mid-engineer
    depends_on: [overlay-user-layers, config-user-layers]
    files:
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
        - RenderRepoLayered, tiers.LoadLayered (including its committed
          .agents/overlay/overlay.toml read at tiers/load.go:216) and prompts switch from
          overlay.Layers to overlay.UserLayers(GlobalDir, RepoHomeDir). The committed
          .agents/overlay/ layer is gone; RepoOptions.Root only says whether a checkout
          render is requested.
        - overlay.Layers stays: overlay.Load still calls it for overlay_formulas.go
          (deleted in cli-scope-commands) and the authoring lints (personalint,
          adaptercheck). retire-repo-mode deletes it.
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
      `go build ./...` passes (overlay.Load and its callers untouched).

  # ---- Wave 4 (2 parallel, file-disjoint) ----
  - id: user-install-and-render
    title: User target on ~/.lotan/user-assets, consumer render, full rendered suite, agy overlay agents, migration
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
      - internal/install/stealth.go
      - internal/install/repo_render.go
      - internal/install/repo_render_test.go
      - internal/install/migrate.go
      - internal/install/migrate_test.go
      - internal/adapters/skill.go
      - internal/adapters/skill_test.go
      - internal/adapters/user_agents.go
      - internal/adapters/user_agents_test.go
      - internal/activation/activate.go
      - internal/activation/check.go
      - internal/activation/check_test.go
      - internal/activation/user.go
      - internal/activation/user_test.go
      - internal/activation/stealth_test.go
      - internal/cli/init_adapters_test.go
      - internal/skilllint/lint.go
      - internal/skilllint/owned.go
      - internal/skilllint/lint_test.go
      - internal/skilleval/plan.go
    spec: |
      Targets:
        - install.ResolveTarget(layout): source -> repo Target (core-only render, no user
          overlay); otherwise the user Target, Root = UserCoreRoot, with .beads/formulas/
          paths split onto FormulasDir.
        - Keep IsPayloadSource as a wrapper over config.IsLotanSource until cli-scope-commands.
        - expectedEntries(user) applies RewriteCoreRefs(coreRoot = UserCoreRoot), so the user
          core, formulas and inlined harness agents are absolute. It also emits the user
          render: core + global overlay adapters under rendered/.
        - Delete RenderUserSkills, UserSkillWrapperPath and UserSkillWrapperPattern (callers:
          install/scope.go, install/verify_adapters.go, install/expected_test.go,
          adapters/skill_test.go, cli/init_adapters_test.go). Keep UserScopeSkills only for the
          lint preamble. A private pattern in install still lets verify report
          marker-bearing .lotan/pi-resources wrappers as obsolete, and init retires them.
      agy overlay agents (design.md decision 6):
        - adapters.RenderUserAgyOverlay(repoKey, rendered) maps each overlay-derived agy agent
          of a repository render (add-mode persona, or a core persona an overlay appends to or
          overrides) to .lotan/harness/gemini/plugins/lotan/agents/agy-ovl-<h8>-<name>.md
          (h8 = first 8 hex of sha256(OwnerRepoKey || RepoKey)), frontmatter name
          "agy-ovl-<h8>-<name>", the generated marker and a `lotan-overlay-repo: <key>` line,
          body rewritten with RewriteCoreRefs.
        - expectedEntries(user) adds these for every repository in ~/.lotan/repos.json whose
          rendered root exists, so verify flags any other agy-ovl-* file as Unexpected;
          reconcile retires marker-bearing agy-ovl-* files no longer expected (an overlay or a
          repository went away); an unmarked one is reported, never removed.
      Consumer render (replaces InstallStealth):
        - InstallRepoRender(roots, opts) renders core + both user layers into RenderedRoot,
          activates <RenderedRoot>/.pi/settings.json (activation.ActivateRendered), and runs
          bd init only when TrackerDir is under ~/.lotan.
        - Move the helpers it shares with install/stealth.go (writeTree, initTracker,
          trackerPrefix, the keyed config writer) into repo_render.go; InstallStealth,
          StealthTarget, StealthOptions and StealthReport stay in stealth.go, compiling,
          until cli-scope-commands deletes them.
        - Writes sandbox auto/isolated keys to <RepoDir>/config.toml when unset; never writes
          [repo] mode or [tracker] shape.
        - A per-repo overlay formula is refused; global overlay formulas go to FormulasDir.
      Skill lint: the UserScopeSkills preamble now runs in rendered wrappers, so skilllint
      replaces its private .lotan/pi-resources slot with rendered-root recognition: a
      <root>/rendered/.agents/skills/<name>/SKILL.md (user or repository render) pairs with
      the canonical source its absolute pointer names under <core root>/.lotan/. skilleval
      drops its pi-resources frontmatter fallback.
      Activation: add ActivateRendered and CheckRendered; ActivateStealth and CheckStealth
      remain as one-line wrappers (callers install/stealth.go and cli/verify_cmd.go) until
      retire-repo-mode deletes them. ActivateUser uses UserCoreRoot and UserLayerDir;
      userCoreRoot no longer probes <home>.
      Legacy home-root core: legacy_retire removes ~/.lotan/{adapters/*.toml,
      adapters/templates,personas,schemas,scripts,skills,workflows,pi-resources} files equal
      to a recorded payload or carrying the generated marker; verify reports the rest as
      legacy-user-core.
      Migration (MigrateUserLayout(layout), idempotent; a global part keyed by
      ~/.lotan/migrations/user-scope-default-install.done and a per-repo part keyed by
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
      Legacy checkout install (used by init, update and the release watch):
        RetireCheckoutInstall(roots, live bool) removes, only when live is false, untracked
        (git ls-files says so) files under <primary checkout>/.lotan/, <primary
        checkout>/.beads/formulas/lotan-*.formula.toml and mol-lotan-*.formula.toml (these
        shadow ~/.beads/formulas in bd's search order) and marker-bearing untracked
        .agents/ wrappers; with live true it reports "deferred". Tracked files are never
        touched.
    acceptance_tests: |
      Unit tests:
        - ExpectedEntries(user) bytes carry absolute refs; verify after install is clean; a
          hand-edited installed file is Modified
        - formulas land in FormulasDir
        - consumer render writes nothing under the checkout (tree compare)
        - an overlay persona of a registered repo installs agy-ovl-<h8>-<name>.md; removing the
          overlay retires it at the next reconcile; an unmarked agy-ovl-* file is reported
        - two repos with the same persona name get distinct agy files
        - a legacy home-root core is retired except a user-modified file, which is reported
        - `lotan skill lint ~/.lotan/user-assets/rendered/.agents/skills/lotan-skill-author/SKILL.md`
          lints the owned pair (wrapper + canonical source), not a standalone skill
        - migration copies forward, never overwrites, snapshots once, is idempotent, and
          seeds from committed files only when the user level is empty
        - RetireCheckoutInstall removes untracked checkout formulas and .lotan/ only when not
          live, and never a tracked file
        - an unsafe home path refuses with nothing written
        - `go build ./...` passes with install/stealth.go and cli/init_stealth.go unchanged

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
      - internal/install/scope.go
      - internal/install/scope_test.go
      - internal/install/verify.go
      - internal/install/verify_adapters_test.go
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
      - internal/update/update_test.go
      - internal/update/record.go
      - internal/update/watch.go
      - internal/update/watch_test.go
      - internal/update/watch_reconcile_test.go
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
      "--user/--stealth were removed; run `lotan <cmd>`" before any read (settled decision 2;
      see design.md decision 10 for the one-time old-binary child call this fails).
      Delete init_stealth.go, init_stealth_test.go, install/stealth.go (+ test) and
      install.IsPayloadSource/PayloadSourceMarker (scope.go, scope_test.go); release_watch
      uses config.IsLotanSource. conduct.go's unsandboxed warning applies to every consumer
      repository with backend "none".
      Command behavior follows design.md decision 9 table:
        init:
          - consumer: MigrateUserLayout -> user Install -> InstallRepoRender -> user Pi
            settings -> repos.Touch -> RetireCheckoutInstall(live = any live run of the
            repository) -> telemetry.
          - outside a repo: user Install + user Pi settings (global migration part).
          - source: today's repo scope.
        update, update --assets-only and the release watch (one code path, user target
        only in every scope; the source checkout and a consumer checkout are never
        reconciled):
          1. MigrateUserLayout for the current repository (global part outside one).
          2. User target: when ~/.lotan/user-assets holds no install but the host has a
             legacy home-root core, a user-scope record, or a repository in
             ~/.lotan/repos.json, create the root (fspath.EnsurePrivateDir) and run
             install.Install (fresh); otherwise the gated reconcile, as today.
          3. Re-render every registered consumer whose RenderedRoot exists
             (update.Request.AfterReconcile hook).
          4. RetireCheckoutInstall for the current repository (live = any live run).
          A release-build loop runs 1-4 at start, before its first dispatch (the existing
          pending start reconcile), and warns, never stops, on failure.
        update.AssetsArgv emits `update --assets-only` with no scope flag and one target;
        update.Request.Targets is [user]. Delete update/publish.go, publish_test.go,
        watch.go's publish path, install.ReconcileLocal, ReconcileLocalInstalled,
        ReconcileInstalled and the formulaTracking overlay read in overlay_formulas.go and
        verify.go (materialized checkout overlay formulas no longer exist).
        verify: the consumer findings of decision 9 (git ls-files based for committed
          leftovers), misplaced lifecycle tables (exit 1), unsandboxed-consumer warning;
          uses activation.CheckRendered.
        activate:
          - consumer: re-render <rendered>/.pi/settings.json + merge user bindings; a profile
            arg exits 2.
          - outside: user bindings.
          - source: activate <profile>.
        tiers resolve: delete LOTAN_STEALTH and user-assets probing; use the layout options.
        config --paths adds: scope, core_root, formulas_dir, rendered_root, user_layer_dir,
          repo_layer_dir, owner_repo_key, repo_key.
      Integration journeys (design.md IT Impact):
        - IT-TRUST-02 rewritten to consumer zero-commit onboarding, binding
          Invariant "isolation:consumer-zero-commit"; delete its stealth fixtures.
        - IT-ISO-06 run in a consumer repo; drop the Three-layer SpecRef.
        - IT-THR-02 sub-journeys without --user / LOTAN_STEALTH (including the line-741
          primary-checkout core, moved to the user core); assert that a registered repo's
          overlay persona installs agy-ovl-<h8>-<name>.md and verify passes, and that
          removing it retires the file; drop the Three-layer SpecRef.
        - IT-COND-01 asserts the spawned pane env carries LOTAN_ASSETS_ROOT and
          LOTAN_RENDERED_ROOT, and that editing the installed lotan-research.md moves
          the next spawn's prompt_fingerprint
          (`// itaudit:drift-reviewed=user-scope-default-install`).
    acceptance_tests: |
      `mise run go:test`, `mise run go:test:it` (Tier-1 count unchanged) and
      `mise run go:it:audit` pass.
      Cases:
        - `lotan init --user` / `--stealth` / `verify --user` / `update --assets-only --user`
          exit 2 naming the plain command
        - consumer `init --yes` leaves HEAD, `git ls-files` and `git status --porcelain`
          unchanged, and a forged marker stays consumer
        - from a linked worktree without .lotan/, every .lotan/ path in the installed
          lotan-build formula exists
        - verify lists committed .agents/overlay/, marker wrappers and [ux] in lotan.toml
        - update never runs gh or pushes, never writes the checkout of the source or a
          consumer repository
        - on a host with only the legacy ~/.lotan/skills layout, `lotan update --assets-only`
          creates and fills ~/.lotan/user-assets and migrates the user layers
        - an untracked checkout .beads/formulas/lotan-build.formula.toml is removed by update
          when no run is live and kept (reported deferred) while one is
        - watch: a swapped image whose old-binary child exited 2 recorded nothing, and the
          restarted image's start reconcile installs the user core

  # ---- Wave 6 ----
  - id: retire-repo-mode
    title: Retire [repo] mode, stealth names and remaining shims
    owner: mid-engineer
    depends_on: [cli-scope-commands]
    files:
      - internal/config/stealth.go
      - internal/config/stealth_test.go
      - internal/config/tiers.go
      - internal/config/tiers_test.go
      - internal/config/lifecycle.go
      - internal/config/types.go
      - internal/config/decode.go
      - internal/config/enterprise.go
      - internal/config/load.go
      - internal/config/load_test.go
      - internal/config/tracker_identity.go
      - internal/config/telemetry.go
      - internal/config/telemetry_test.go
      - internal/assetroots/roots.go
      - internal/assetroots/roots_test.go
      - internal/harness/adapter.go
      - internal/harness/adapter_test.go
      - internal/activation/activate.go
      - internal/activation/check.go
      - internal/activation/check_test.go
      - internal/activation/stealth_test.go
      - internal/adapters/overlay.go
      - internal/adapters/render.go
      - internal/adapters/render_test.go
      - internal/overlay/layers.go
      - internal/overlay/overlay.go
      - internal/overlay/overlay_test.go
      - internal/prompts/prompts.go
      - internal/prompts/prompts_test.go
      - internal/prompts/supervisor_skill_test.go
      - internal/scheduler/acceptance.go
      - internal/scheduler/epiccloseout.go
      - internal/scheduler/epiccloseout_test.go
      - internal/scheduler/panemodel.go
      - internal/scheduler/panemodel_harness_test.go
      - internal/scheduler/paneorchestrator.go
      - internal/install/repo_render.go
      - internal/cli/config_cmd.go
      - internal/cli/conduct.go
      - internal/cli/conduct_sandbox_test.go
      - internal/cli/fleet_test.go
      - internal/cli/tiers_cmd.go
      - internal/cli/tiers_cmd_test.go
      - internal/cli/verify_cmd.go
      - internal/cli/worker_cmd.go
      - internal/cli/worker_cmd_test.go
      - internal/cli/testdata/golden/TestConfigGolden/
    spec: |
      Delete (every file that references each symbol today is listed above; earlier
      packages may already have removed some references):
        - config: LoadStealth, localRepoMode*, stealthLayers*, IsStealth, RepoModeAuto,
          RepoModeStealth, RepoModeCommitted, UserAssetsDir, UserAssetsDirName, the
          forceStealth path, and the Config.Repo field with its decode and validation.
          The [repo] table becomes a retired key: warned once per layer, ignored, never
          refused. config_cmd.go drops configRepoDocument; regenerate TestConfigGolden.
        - assetroots: Stealth()/Committed() constructors, EnvStealth; Roots.Stealth and
          Roots.SkipRepoLayer become Roots.Scope (source|consumer|user); update every
          reader (harness/adapter.go stealthDir -> renderedDir, cli/worker_cmd.go,
          scheduler/paneorchestrator.go, scheduler/panemodel.go, install/repo_render.go).
        - activation: ActivateStealth and CheckStealth wrappers.
        - adapters: RenderStealth (RenderRepoLayered remains).
        - overlay: Layers; overlay.Load (kept for the personalint and adaptercheck authoring
          lints) builds its single committed-repo LayerSpec directly.
      `go vet` and `deadcode` (mise run go:lint) report nothing new.
    acceptance_tests: |
      `go build ./...`, `mise run go:test`, `mise run go:lint` and `mise run go:test:it`
      pass. `grep -rE 'RepoModeStealth|IsStealth|LoadStealth|UserAssetsDir\b|SkipRepoLayer|
      ActivateStealth|CheckStealth|RenderStealth|overlay\.Layers\(|EnvStealth|LOTAN_STEALTH'
      internal cmd` finds only retired-key warning text. A config layer with
      [repo] mode = "stealth" loads with one warning and the committed layer is read.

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
     - `repos/tehomio/tevel/lifecycle.toml`: `deploy_adapter = "deploy"` only. tevel's `[quality_gates]`, `[terminal_gate]` and `[handoff]` equal the core defaults and are dropped.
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
     - `.agents/persona-standards.toml`, if Lotan-only
     - `.pi/settings.json`
     - `.pi/persona-profiles/claude.json`
     - `.config/mise/conf.d/scheduler.toml` (`sched:*` tasks)
     - `docs/scheduler.md`
     - Lotan sections of `docs/agent-tooling.md` and `docs/antigravity.md`
   - **Trim** `.agents/lifecycle.toml` to `[architecture]` and `[architecture.miro]`: delete `deploy_adapter`, and delete `[quality_gates]`, `[terminal_gate]` (with `ready_for_review`) and `[handoff]`, which equal the core defaults.
   - **Trim** `.agents/instruction-budget.toml`: keep the `AGENTS.md` budget (`mise run agents:lint` and `.config/mise/conf.d/python.toml:170` still check it), and drop the `.agents/overlay/personas/infra-devops-engineer.md` entry.
   - **`.gitignore`:** delete lines 86–116 (scheduler state, Build scratch, materialized assets).
   - **`.config/mise/scripts/init.sh`:** step 7 becomes `lotan init --yes` and `lotan verify`.
   - **Also:** the `.config/mise/conf.d/main.toml:72` description, and the `.config/mise/conf.d/beads.toml:35` comment naming `.agents/lotan.toml [tracker]`.
   - **Keep:** lotan-server infra, `docs/runbooks/lotan-hub-dispatch.md`, `.beads/*`, `.pi/prompts/opsx-*`, `.agents/skills/{beads,openspec-*}`, `.agents/skills/.openspec-target`, `.agents/README.md`, `.agents/docs/**`.
5. **tevel PR (b), review.** Rewrite `AGENTS.md`, `.agents/README.md`, `.agents/docs/**` (57 files), the `openspec-*` and `beads` skills, and `.config/mise/conf.d/beads-metrics.toml` comments, keeping repository rules without Lotan.
