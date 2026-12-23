# lotan/payload Specification Delta

## ADDED Requirements

### Requirement: User-scope core, formula and rendered roots

The user scope SHALL install:
- the core under `~/.lotan/user-assets/`;
- formulas under `~/.beads/formulas/`;
- harness entries in their harness user directories.

It SHALL render core plus `~/.lotan/overlay/` into `~/.lotan/user-assets/rendered/`, and each consumer repository (core plus both user overlay layers) into `~/.lotan/repos/<hash>/rendered/`. It SHALL retire the legacy home-root core under `~/.lotan/`, and publish no private `pi-resources` wrapper.

#### Scenario: A user-scope install fills the user roots

- **WHEN** `lotan init --yes` runs outside a repository
- **THEN** `~/.lotan/user-assets/.lotan/workflows/lotan-build.md`, `~/.beads/formulas/lotan-build.formula.toml` and `~/.lotan/user-assets/rendered/.agents/skills/lotan-build/SKILL.md` exist, and nothing is written under `~/.lotan/skills/`

#### Scenario: A consumer render carries settings and harness adapters

- **WHEN** a consumer repository configured for the `claude` harness is onboarded
- **THEN** its rendered root holds `.agents/skills/`, `.agents/agents/`, `.agents/agy-agents/`, `.pi/settings.json` and `.claude/`

#### Scenario: The legacy home-root core is retired

- **WHEN** `~/.lotan/skills/lotan-build.md` equals a recorded payload and `~/.lotan/scripts/x.py` was edited by the user
- **THEN** init removes the first, keeps the second, and `verify` reports the second as `legacy-user-core`

### Requirement: Installed core references are absolute outside the source repository

Outside the source repository, installed core text SHALL name each payload file it references by absolute path under `<core root>/.lotan/`. This covers `.lotan/{skills,workflows,personas}` Markdown, formulas, and inlined user persona agents. Directory mentions, placeholders and scripts stay unchanged. `verify` SHALL judge files against the rewritten bytes. A core root needing shell quoting SHALL be refused with nothing written.

#### Scenario: A worker worktree resolves every core path

- **WHEN** a consumer repository's linked worktree holds no `.lotan/` and the installed `lotan-build` formula and workflow are read
- **THEN** every `.lotan/` file path they name is absolute and exists

#### Scenario: A home path with a space is refused

- **WHEN** `HOME` is `/home/a b` and `lotan init --yes` runs
- **THEN** it exits `1`, naming the path, and writes nothing

#### Scenario: Placeholders and scripts are untouched

- **WHEN** a core skill names `.lotan/skills/<name>.md` and a core script names `.lotan/scripts/report_position.py` in its docstring
- **THEN** both installed files keep those texts byte for byte

### Requirement: User-level overlays with opt-in `append` and `override` modes

Overlays SHALL compose exactly two layers, `~/.lotan/overlay/` then `~/.lotan/overlay/repos/<key>/`, ignoring reserved root entries (`repos/` and the layer `.toml` files). Entries default to `add`. `append` and `override` inline persona bodies into both `.agents/agents/<name>.md` and `.agents/agy-agents/agy-<name>.md`. `deploy/` is allowed only per repository. A per-repository formula is refused. A committed `.agents/overlay/` is never read.

#### Scenario: Global and per-repository append addenda compose in layer order

- **WHEN** both user layers declare `append` entries for `lotan-build`
- **THEN** the rendered adapter carries the core body, then the global addendum, then the per-repository addendum, each preceded by its composition marker

#### Scenario: The source checkout render carries no overlay

- **WHEN** `lotan init --yes` runs in `tehomio/lotan` while `~/.lotan/overlay/personas/x.md` exists
- **THEN** no adapter for `x` is written into the checkout

#### Scenario: Deploy is per repository only

- **WHEN** `~/.lotan/overlay/deploy/` exists
- **THEN** rendering refuses it, naming the path, while `~/.lotan/overlay/repos/<key>/deploy/` is accepted

### Requirement: Overlay agy agents are installed per repository under namespaced names

The user scope SHALL install each overlay-derived agy agent of every registered repository as `~/.gemini/config/plugins/lotan/agents/agy-ovl-<h8>-<name>.md`, where `h8` is the first 8 hex of `sha256` of the repository's user key. Each file SHALL carry the generated marker. `verify` SHALL flag any other `agy-ovl-*` file. Reconciles SHALL retire marker-bearing ones whose overlay or repository is gone, and report unmarked ones.

#### Scenario: Two repositories with one persona name get two agents

- **WHEN** the user overlays of `acme/one` and `acme/two` both add persona `ops`
- **THEN** two distinct `agy-ovl-<h8>-ops.md` files exist, each with its own repository's body

#### Scenario: A removed overlay persona is retired

- **WHEN** the `ops` persona is removed from `~/.lotan/overlay/repos/acme/one/` and `lotan update --assets-only` runs
- **THEN** `acme/one`'s `agy-ovl-<h8>-ops.md` is removed, and `verify` exits `0`

### Requirement: The payload and user renders carry the `context-*` suite and `frontier-research-update`

The embedded payload SHALL carry `.lotan/skills/lotan-context-{author,create,audit,test,eval}.md` and `.lotan/skills/lotan-frontier-research-update.md`. The user and repository renders SHALL carry a wrapper for every core skill. Only `lotan-skill-author`, `lotan-persona-author` and `lotan-context-author` are passively advertised. The other lifecycle wrappers carry `disable-model-invocation: true`.

#### Scenario: The user render writes every lifecycle wrapper

- **WHEN** `lotan init --yes` runs
- **THEN** `~/.lotan/user-assets/rendered/.agents/skills/<name>/SKILL.md` exists for each of the 16 lifecycle skills, carrying `disable-model-invocation: true` on `lotan-context-{create,audit,test,eval}` and `lotan-frontier-research-update` and omitting it on `lotan-context-author`

## REMOVED Requirements

### Requirement: The payload and user scope carry the `context-*` suite and `frontier-research-update`

**Reason**: The user scope no longer publishes private `pi-resources` wrappers, and `--user` is removed.
**Migration**: replaced by `The payload and user renders carry the context-* suite and frontier-research-update`.

### Requirement: Zero-commit stealth asset and tracker resolution

**Reason**: Stealth merges into the default consumer layout (settled decision 3).
**Migration**: replaced by `User-scope core, formula and rendered roots`.

### Requirement: Three-layer overlays with opt-in `append` and `override` modes

**Reason**: The committed overlay layer is removed (settled decision 5), and the per-repository layer moves to `~/.lotan/overlay/repos/<key>/`.
**Migration**: replaced by `User-level overlays with opt-in append and override modes`. The one-time migration copies existing files.
