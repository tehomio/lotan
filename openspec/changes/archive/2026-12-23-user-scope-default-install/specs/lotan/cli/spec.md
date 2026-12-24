# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: Lotan resolves one install scope per invocation

`init`, `update`, `verify`, `activate` and `tiers resolve` SHALL resolve exactly one scope with no flag:
- `source` when the repository root holds a regular `internal/payload/gen/main.go` **and** its `origin` or `upstream` remote is `github.com` `tehomio/lotan`;
- `consumer` for any other Git repository;
- `user` outside a repository.

`--user` or `--stealth` SHALL exit `2` before any read or write, naming the plain command.

#### Scenario: A forged source marker stays a consumer

- **WHEN** a repository whose `origin` is not `tehomio/lotan` commits `internal/payload/gen/main.go` and a `.lotan/` tree, and `lotan init --yes` runs
- **THEN** the scope is `consumer`, and nothing under the checkout's `.lotan/` is installed, rendered or read as core

#### Scenario: A fork with an upstream remote is the source

- **WHEN** a checkout with the marker has `origin` `github.com/someone/lotan` and `upstream` `github.com/tehomio/lotan`
- **THEN** the scope is `source`

#### Scenario: Removed scope flags exit 2

- **WHEN** an operator runs `lotan init --user --yes`, `lotan init --stealth --yes` or `lotan verify --user`
- **THEN** the command exits `2`, writes nothing, and its message names `lotan init` (or `lotan verify`)

### Requirement: Plain `lotan init` onboards a consumer repository without writing to it

In a consumer repository, `lotan init` SHALL run the one-time user-layout migration, install the user scope, render the repository into `~/.lotan/repos/<hash>/rendered/`, merge the user-ladder bindings into the Pi user settings, register the repository in `~/.lotan/repos.json`, and prepare its tracker. It SHALL write nothing in the checkout, except retiring an untracked legacy repo-scope install when no run is live.

#### Scenario: Consumer onboarding leaves the checkout untouched

- **WHEN** `lotan init --yes` runs in a clean consumer repository
- **THEN** it exits `0`, `HEAD`, `git ls-files` and `git status --porcelain --ignored` are unchanged, and `~/.lotan/repos/<hash>/rendered/.agents/skills/lotan-build/SKILL.md` exists

#### Scenario: The repository's tracker is used when present

- **WHEN** the checkout has `.beads/`
- **THEN** no `bd init` runs, and without `.beads/` one `bd init` runs in `~/.lotan/repos/<hash>/tracker/`

#### Scenario: Sandbox keys go to the machine-local layer

- **WHEN** the host provides `bwrap` and `pasta` and `~/.lotan/repos/<hash>/config.toml` sets no `[worker.sandbox]` keys
- **THEN** that file gains `backend = "auto"` and `network = "isolated"`, and no `[repo]` or `[tracker]` key is written

#### Scenario: A legacy repo-scope install is retired only when idle

- **WHEN** the checkout holds an untracked, ignored `.lotan/` from an older repo-scope install and a run of the repository is live
- **THEN** init leaves it in place and reports the retirement as deferred; once no run is live, a later init removes it

#### Scenario: Outside any repository init installs the user scope only

- **WHEN** `lotan init --yes` runs in a directory outside any Git repository
- **THEN** the core, formulas, harness assets, the user-wide render and the Pi user settings are written, and no repository render or tracker is created

### Requirement: `update` and the release watch reconcile the user core and every registered consumer render

`lotan update`, `update --assets-only` and the release watch SHALL migrate user layers, reconcile only the user scope (installing it fresh when empty on a host with a legacy core, record or registered repository), re-render every registered repository, and retire untracked checkout Lotan files when no run is live. They SHALL never reconcile any checkout, commit, push or call `gh`. A release-build loop SHALL do this before its first dispatch, warning on failure.

#### Scenario: An asset update writes no branch or pull request

- **WHEN** `lotan update --assets-only` runs in a consumer repository whose user core is behind the binary's payload
- **THEN** the user core and the repository's rendered root match the payload, the checkout is unchanged, and no `git push` or `gh` command runs

#### Scenario: The source checkout is never reconciled

- **WHEN** the release watch runs in `tehomio/lotan`
- **THEN** it reconciles only the user scope and leaves the checkout's `.lotan/` and `.beads/formulas/` untouched

#### Scenario: A host with only the legacy layout is upgraded

- **WHEN** `~/.lotan/skills/` holds an older `--user` install, `~/.lotan/user-assets/` does not exist, and `lotan update --assets-only` runs
- **THEN** `~/.lotan/user-assets/` is created and filled, the user layers are migrated, and the legacy files equal to a recorded payload are retired

#### Scenario: Stale checkout formulas stop shadowing the user formulas

- **WHEN** a consumer checkout holds an untracked `.beads/formulas/lotan-build.formula.toml`
- **THEN** update removes it when no run of the repository is live, and reports it as deferred while one is

#### Scenario: An old binary's scoped child call is refused without blocking the upgrade

- **WHEN** an older release swaps in this binary and runs it as `update --assets-only --user`
- **THEN** the child exits `2` and records nothing, the swap stands, and the restarted loop's start reconcile installs the user scope

### Requirement: `verify` reports leftover committed Lotan assets and misplaced settings

In a consumer repository, `lotan verify` SHALL check the user core (with its absolute references), the rendered root, the user layers and the sandbox posture. It SHALL report a finding (`ok: false`, exit `1`) for each of these:
- tracked generated Lotan assets;
- a committed `.agents/overlay/`;
- Lotan keys in a committed `.pi/settings.json`;
- a lifecycle table in a config layer;
- a legacy user core or unmigrated layer file;
- a per-repository overlay formula.

#### Scenario: Leftover generated assets are listed

- **WHEN** a consumer repository tracks `.agents/skills/lotan-build/SKILL.md` with the generated marker, `.agents/overlay/overlay.toml`, and a `[ux]` table in `.agents/lotan.toml`
- **THEN** `lotan --json verify` exits `1` and lists all three, naming `.agents/lifecycle.toml` for the `[ux]` table

#### Scenario: A legacy home-root core is reported

- **WHEN** `~/.lotan/skills/lotan-build.md` exists and differs from every recorded payload
- **THEN** `lotan verify` reports it as `legacy-user-core`

### Requirement: `activate` in a consumer repository and outside any repository

In a consumer repository, `lotan activate` SHALL re-render the repository's rendered `.pi/settings.json` from the layered tier ladder and merge the user-ladder `subagents` bindings into `$PI_CODING_AGENT_DIR/settings.json`. Outside a repository it SHALL do only the merge. A `<profile>` argument outside the source repository SHALL exit `2`. Symlinked or corrupt settings files SHALL be refused and left untouched.

#### Scenario: Out-of-repository activation merges user bindings

- **WHEN** `$PI_CODING_AGENT_DIR/settings.json` holds custom `defaultProvider` and `packages`, and `lotan --json activate` runs outside a repository
- **THEN** it exits `0` with `changed: true`, keeps both keys, merges `subagents.{agentOverrides,agentOverridesByProvider,reviewerBindings}`, and a second run reports `changed: false`

#### Scenario: A profile argument in a consumer repository is refused

- **WHEN** `lotan activate claude` runs in a consumer repository
- **THEN** it exits `2` and writes nothing

### Requirement: `lotan config --paths` reports the resolved asset roots

`lotan config --paths` SHALL also print `scope`, `core_root`, `formulas_dir`, `rendered_root`, `user_layer_dir`, `repo_layer_dir`, `owner_repo_key` (empty for the path-hash fallback) and `repo_key`. It SHALL print only paths and stay read-only.

#### Scenario: A consumer repository reports its roots

- **WHEN** `lotan --json config --paths` runs in a consumer repository whose `origin` is `git@github.com:Acme/Widget.git`
- **THEN** `scope` is `consumer`, `owner_repo_key` is `acme/widget`, `repo_layer_dir` ends in `.lotan/overlay/repos/acme/widget`, and `rendered_root` ends in `/rendered`

### Requirement: Sandbox posture verification and unsandboxed consumer warnings

In a consumer repository, `lotan verify` SHALL warn without failing (`ok: true`, exit `0`) when `[worker.sandbox] backend = "none"`. It SHALL fail with a `sandbox` finding (exit `1`) when a configured backend or network posture fails host validation. `lotan loop`, `serve` and `attach` SHALL warn once on stderr for a consumer repository with `backend = "none"`.

#### Scenario: An unsandboxed consumer warns without failing

- **WHEN** a consumer repository has `[worker.sandbox] backend = "none"` and clean assets
- **THEN** `lotan verify` prints `warning [sandbox]:`, sets `ok: true` with a `sandbox` warning, and exits `0`

#### Scenario: A broken configured sandbox fails

- **WHEN** a consumer repository sets `backend = "bwrap"` on a host without `bwrap`
- **THEN** `lotan verify` prints `refused [sandbox]:` and exits `1`

### Requirement: The tracker commit follows the user-level tracker identity and the bd metadata database

`lotan tracker commit` and the interval commit SHALL read the identity through the shared reader (lotan/configuration) and probe `bd dolt status --json`:
- **Server shape:** durable only when the probe reports `external`, running, and the identity's host, port and database. Loopback names are one host. Otherwise `server-mismatch`, with nothing committed and nothing pushed.
- **Local shape:** needs `embedded`; best-effort commit, no remote.

Flags, JSON fields and exit codes are unchanged.

#### Scenario: A database from another repository is a mismatch

- **WHEN** the user layer sets `shape = "server"`, host `localhost`, port `3307`, `.beads/metadata.json` names `dolt_database = "zaphon"`, and the probe reports `external`, running, `127.0.0.1:3307`, database `tevel`
- **THEN** the result is not durable with reason `server-mismatch`, and no `bd dolt commit` runs

#### Scenario: A matching server commits once

- **WHEN** the identity and the probe agree on host, port and database, and the `issues` table is dirty
- **THEN** one `bd dolt commit` runs, and the result is durable and committed with `pushed` false

#### Scenario: The default shape is local

- **WHEN** no user layer sets `[tracker] shape` and the probe reports `embedded`
- **THEN** a claim is durable without a remote, with `pushed` false, and no push, pull or remote command runs

### Requirement: A failed or contradicting tracker probe halts a claim under the resolved identity

A probe that fails, is not a JSON object, or reports another mode SHALL report `mode-probe-failed`. A probe whose mode contradicts the resolved shape SHALL report `shape-mismatch`. An unreadable or invalid identity SHALL report `identity-invalid` before any bd command. Each SHALL be not durable and commit nothing, so a claim halts with `claim-replication-halted`. A local-shape claim SHALL never halt for lack of a remote.

#### Scenario: Server shape on embedded bd

- **WHEN** the user layer sets the server shape and the probe reports mode `embedded`
- **THEN** the result is not durable with reason `shape-mismatch`, its `mode` is `embedded`, the note names `~/.lotan/overlay/config.toml`, and no `bd dolt commit` runs

#### Scenario: Server shape without bd metadata

- **WHEN** the user layer sets the server shape and the tracker's `.beads/metadata.json` is absent
- **THEN** the result is not durable with reason `identity-invalid`, naming `.beads/metadata.json`, and no bd command runs

### Requirement: Offline `lotan tiers resolve` resolves the detected scope's ladder

`lotan [--repo TARGET] [--json] tiers resolve [--agy] [--family F] [--provider P] [--json] <persona>` SHALL be offline and read-only, and SHALL resolve the scope's layered ladder (lotan/tiers) with the user overlay personas. It SHALL never read `.agents/overlay/`. It SHALL exit `2` on invalid usage (including `--user`) and `1` on lookup or validation errors, enforce tier floors, and emit `lotan.tiers.resolve/v1`.

#### Scenario: A consumer worktree resolves from the user core plus its committed override

- **WHEN** `lotan tiers resolve --agy mid-engineer --json` runs in a linked worktree of a consumer repository that has no `.lotan/` and has a branch-local `.agents/agy-tiers.toml`
- **THEN** it exits `0` with `target: "agy"` and the binding from `~/.lotan/user-assets` layered with the worktree override

#### Scenario: A committed overlay persona is not resolvable

- **WHEN** the checkout carries `.agents/overlay/overlay.toml` declaring persona `wt-specialist`, and no user overlay declares it
- **THEN** `lotan tiers resolve wt-specialist` exits `1`, naming an unknown persona

#### Scenario: Conflicting flags exit with usage code 2

- **WHEN** an operator invokes `lotan tiers resolve --agy --provider anthropic mid-engineer` or `lotan tiers resolve --family gemini mid-engineer`
- **THEN** the command exits `2` with a usage diagnostic on stderr

### Requirement: User-scope installs publish inlined `agy` and Pi persona agents with absolute references

User-scope `init`, `update` and `verify` SHALL install, refresh and verify inlined canonical persona agents at `~/.gemini/config/plugins/lotan/agents/agy-<name>.md` and `$PI_CODING_AGENT_DIR/agents/lotan/<name>.md`. Their core references SHALL be absolute under `~/.lotan/user-assets/.lotan/`. `verify` SHALL flag missing, modified or stray files there, and leave sibling `$PI_CODING_AGENT_DIR/agents/*.md` untouched.

#### Scenario: Init and verify manage both user-scope persona directories

- **WHEN** `lotan init --yes` runs outside a repository with `HOME` and `PI_CODING_AGENT_DIR` set
- **THEN** both directories hold every canonical persona with no repo-relative `.lotan/` file reference, and `lotan verify` exits `0`

#### Scenario: A stray file fails verify while a sibling agent passes

- **WHEN** `$PI_CODING_AGENT_DIR/agents/custom.md` and `$PI_CODING_AGENT_DIR/agents/lotan/stray.md` both exist
- **THEN** `lotan verify` reports `stray.md` as `Unexpected`, exits non-zero, and leaves `custom.md` untouched

## MODIFIED Requirements

### Requirement: User-scope `lotan install` publishes supervisor skills for `agy`

User-scope `lotan init` and `lotan update` SHALL render generated `SKILL.md` wrappers for `lotan-supervisor` and every `lotan-supervisor-*` plugin skill into `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md`. Each wrapper SHALL carry an absolute pointer to `~/.lotan/user-assets/.lotan/skills/<name>.md`. User-scope `lotan verify` SHALL report stray or removed files under `~/.gemini/config/plugins/lotan/skills/` as `Unexpected`.

#### Scenario: User-scope install places supervisor skill wrappers in the `agy` Lotan plugin

- **WHEN** `lotan init --yes` installs the user scope
- **THEN** generated `SKILL.md` wrappers for `lotan-supervisor` and `lotan-supervisor-*` exist under `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md`, pointing to `~/.lotan/user-assets/.lotan/skills/<name>.md`

## REMOVED Requirements

### Requirement: A failed or contradicting tracker probe halts a claim

**Reason**: Its scenarios assume a committed identity, which is retired.
**Migration**: replaced by `A failed or contradicting tracker probe halts a claim under the resolved identity`.

### Requirement: Offline `lotan tiers resolve` CLI resolver

**Reason**: `--user`, `LOTAN_STEALTH` and the primary-checkout core lookup are removed.
**Migration**: replaced by `Offline lotan tiers resolve resolves the detected scope's ladder`.

### Requirement: User-scope `lotan init`, `update`, and `verify` publish inlined `agy` and Pi persona agents

**Reason**: `--user` is removed, and the inlined bodies now carry absolute references.
**Migration**: replaced by `User-scope installs publish inlined agy and Pi persona agents with absolute references`.

### Requirement: init installs harness assets only with --user

**Reason**: `--user` is removed. Every user-scope `lotan init` installs harness assets.
**Migration**: run `lotan init --yes`.

### Requirement: Zero-commit stealth onboarding (`lotan init --stealth`)

**Reason**: Stealth merges into the default consumer onboarding (settled decision 3).
**Migration**: run `lotan init --yes`. Its zero-commit guarantee is `Plain lotan init onboards a consumer repository without writing to it`.

### Requirement: Sandbox posture verification and stealth startup warnings

**Reason**: Stealth mode no longer exists.
**Migration**: replaced by `Sandbox posture verification and unsandboxed consumer warnings`.

### Requirement: Repo-scoped `lotan update` publishes asset updates via temporary worktree PR

**Reason**: Consumer repositories hold no repo-scope install, and the source repository is never reconciled. The publisher has no caller.
**Migration**: none. Assets update in place at user scope.

### Requirement: `lotan activate --user` merges user-scope Pi subagent bindings

**Reason**: `--user` is removed.
**Migration**: run `lotan activate` outside a repository or in a consumer repository.

### Requirement: The tracker commit follows the committed tracker identity

**Reason**: The identity is user-level, and the database comes from `.beads/metadata.json` (settled decision 7).
**Migration**: replaced by `The tracker commit follows the user-level tracker identity and the bd metadata database`.

### Requirement: A repository with no tracker identity is refused

**Reason**: The built-in default shape is `local`, so an identity always resolves. A server-mode bd without a server identity reports `shape-mismatch`.
**Migration**: set `[tracker] shape = "server"`, `server_host` and `server_port` in `~/.lotan/overlay/config.toml` (or per repository).
