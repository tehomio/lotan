# lotan/cli/core Specification

## Purpose
Core `lotan` CLI lifecycle and inspection commands: `init`, `verify`, `activate`, `config`, `status` (lifecycle policies and registrations), user telemetry setup, install-scope resolution, repository registry, sandbox posture, and JSON schemas.

## Requirements
### Requirement: init configures user telemetry

After its asset step, `lotan init` SHALL configure user telemetry, both when it installed assets and when the scope was already installed, never after a declined install prompt. It SHALL read the merged, validated `[telemetry]` table and SHALL be the only writer of the user telemetry configuration file, writing only the bytes `telemetry.RenderOTLPFile` returns. With `enabled` true and no endpoint configured it SHALL report telemetry not configured with reason `no-telemetry-source`, run no Vault command and contact no credential source. When attributes are configured it SHALL write a user file holding only the attribute keys, so an environment-supplied endpoint exports with them; otherwise it SHALL leave a file without `LOTAN_TELEMETRY_DISABLED` untouched and SHALL remove a file carrying it.

#### Scenario: A repository without a telemetry source

- **WHEN** the scheduler configuration has no `[telemetry]` source
- **THEN** no Vault command runs, no file is written, and `init` reports telemetry not configured with reason `no-telemetry-source`

#### Scenario: Attributes without a configured endpoint

- **WHEN** `enabled` is true, no endpoint is configured and `[telemetry.attributes]` sets `team`
- **THEN** `init` writes a user file holding only the attribute keys and no endpoint, header or token, replacing any existing file

#### Scenario: Re-enabling removes the disabled marker

- **WHEN** the operator removes `enabled = false`, neither an endpoint nor attributes are configured, and the user file carries `LOTAN_TELEMETRY_DISABLED`
- **THEN** `init` removes the user file and reports telemetry not configured with reason `no-telemetry-source`

#### Scenario: A declined prompt configures nothing

- **WHEN** the operator answers no to the install prompt
- **THEN** no Vault command runs and no file is written

#### Scenario: A repository's committed table cannot direct init

- **WHEN** the repository's committed configuration sets a local-only `[telemetry]` key naming a foreign Vault address
- **THEN** no Vault command runs, no file is written, and `init` reports telemetry not configured with reason `config-error` and exits with its normal status

### Requirement: init reads the token through the operator's Vault session

With `enabled` true and an endpoint configured, `lotan init` SHALL read the credential once from the inferred source: `vault` through the operator's existing Vault command-line session exactly as before (it SHALL NOT log in, prompt, or pass the token on any command line); `env` from the variable `credential_env` names in its own environment; `file` from `credential_file`, opened without following symlinks and accepted only when it is a regular file owned by the user with mode 0600 or stricter. Every source SHALL accept only one printable line of at most 4096 bytes. An unset or empty variable SHALL be reason `credential-env-unset`; a refused or unreadable file SHALL be reason `credential-file-refused`. With no credential source the file SHALL carry no credential header.

#### Scenario: A logged-in operator gets a configured machine

- **WHEN** an operator with a valid Vault session runs `lotan init --yes` in a repository whose configuration carries a `[telemetry]` source
- **THEN** `init` reports telemetry configured from Vault

#### Scenario: A group-readable credential file is refused

- **WHEN** `credential_file` names a file of mode 0640
- **THEN** no file is written and `init` reports reason `credential-file-refused`

### Requirement: init writes the user telemetry configuration file

`lotan init` SHALL write the user telemetry configuration file (lotan/observability R13) atomically, mode 0600 in a directory of mode 0700, from `telemetry.RenderOTLPFile`: the endpoints, protocol, `LOTAN_TELEMETRY_SIGNALS_OFF` from the `*_enabled` keys, `OTEL_EXPORTER_OTLP_HEADERS` with the credential header `credential_header` carrying `credential_prefix` plus the token followed by the static headers, and both attribute maps. It SHALL rewrite the file only when its content would change. A configuration holding only today's keys SHALL produce the same Vault invocation and a byte-identical user file.

#### Scenario: Today's table writes today's file

- **WHEN** `init` configures telemetry from Vault with only `otlp_endpoint`, `otlp_protocol` and the three Vault keys set
- **THEN** the file exists with mode 0600 and is byte-identical to the three lines written before this change

#### Scenario: The written file has exactly three keys

- **WHEN** `init` configures telemetry from Vault with only today's keys set
- **THEN** the file exists with mode 0600 and holds exactly the three keys

#### Scenario: Rotation is a re-run

- **WHEN** the ingest token changes in Vault and the operator re-runs `lotan init --yes`
- **THEN** the file is rewritten carrying the new token

### Requirement: init telemetry failures never fail init

When the Vault command is missing, a credential read fails, the value is rejected, rendering fails (reason `render-failed`) or the write fails, `lotan init` SHALL leave the existing file untouched, SHALL report telemetry configured or disabled from the existing file when a reader would accept it and not configured with the failure's reason otherwise, and SHALL exit with the status it would have had without the telemetry step.

#### Scenario: No Vault command still succeeds

- **WHEN** no Vault command is on PATH and no file exists
- **THEN** `init` exits with its normal status and reports telemetry not configured with reason `vault-cli-missing`

#### Scenario: A failed read keeps the existing file

- **WHEN** the Vault read fails and a valid file already exists
- **THEN** the file is unchanged and `init` reports telemetry configured from the existing file

### Requirement: init reports the telemetry outcome without the token

`lotan init` SHALL report the telemetry outcome as one text line and, with `--json`, as a `telemetry` object carrying whether telemetry is configured, `disabled`, the file path, the endpoint host, the source (`vault`, `env`, `file`, `config`, `existing` or `none`), `credential_source` (`vault`, `env`, `file` or `none`) and the reason. The credential, a header value and an attribute value SHALL appear in no output, error text or JSON.

#### Scenario: The token never reaches output

- **WHEN** `init --json` configures telemetry from Vault with a known token
- **THEN** the token occurs in neither stdout nor stderr, and the JSON `telemetry` object has source `vault` and `credential_source` `vault`

### Requirement: verify judges harness assets at their destination

User-scope `lotan verify` SHALL judge every harness payload asset at its user-level destination exactly as it judges any other asset, so a missing or modified harness asset makes user-scope `verify` fail. Source-scope `lotan verify` SHALL judge no harness asset: its report and `--json` `assets` SHALL carry no harness entry, its `harness` array SHALL be empty, its exit status SHALL NOT depend on any harness asset, and it SHALL print one note saying harness assets are judged at user scope.

#### Scenario: A deleted adapter fails verify

- **WHEN** the installed adapter bundle is deleted and every other asset matches
- **THEN** user-scope `lotan verify` reports the bundle missing and exits non-zero

#### Scenario: A deleted adapter does not fail source-scope verify

- **WHEN** the installed adapter bundle is deleted and every source-scope asset matches
- **THEN** source-scope `lotan verify` lists no harness asset, prints the note about user-scope verification, and exits 0

### Requirement: verify reports telemetry status informationally

`lotan verify` SHALL report the user telemetry configuration as one text line and, with `--json`, as a `telemetry` object carrying whether telemetry is configured, `disabled`, the file path, the endpoint host, `credential_source` from the configuration when it loads and, when not configured, the reason. A file carrying `LOTAN_TELEMETRY_DISABLED` SHALL be reported as `telemetry: disabled`. The status SHALL never change the exit status, and no file value other than the endpoint host SHALL be printed.

#### Scenario: Unconfigured telemetry is informational

- **WHEN** every asset matches and no user telemetry configuration file exists
- **THEN** `lotan verify` reports telemetry not configured and exits 0

#### Scenario: Verify shows the disabled marker

- **WHEN** the user file carries `LOTAN_TELEMETRY_DISABLED=true`
- **THEN** `verify` prints `telemetry: disabled` and its JSON has `disabled` true and `configured` false

### Requirement: config lists registrations

`lotan config` SHALL list the one registration of the repository's fleet; it lists no `[[fleets]]` declarations.

#### Scenario: Registrations with and without a cutoff

- **WHEN** the fleet's registration stores `max_priority` 0
- **THEN** `lotan --json config` lists exactly that one registration with `max_priority` 0, `registry_errors` is empty, and no `[[fleets]]` declaration is listed

#### Scenario: A registration without a cutoff

- **WHEN** the fleet's registration stores no `max_priority`
- **THEN** `lotan --json config` lists that one registration with `max_priority` null

### Requirement: init disables telemetry from the enabled key

When the resolved `enabled` is false, `lotan init` SHALL contact no credential source: no Vault command, no read of the `credential_env` variable and no open of `credential_file`. It SHALL report the line `telemetry: disabled` and, with `--json`, `disabled` true.

#### Scenario: A local false beats a committed true

- **WHEN** the committed layer sets `enabled = true`, the local layer sets `enabled = false`, and a user file holds a bearer token
- **THEN** no credential source is contacted and `init` reports `telemetry: disabled`

### Requirement: init writes the disabled marker

When the resolved `enabled` is false, `lotan init` SHALL rewrite the user file to `LOTAN_TELEMETRY_DISABLED=true` plus only `LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES`, when `local_log_max_bytes` is not the default, and the configured attribute keys. No endpoint, protocol, header or stored token SHALL survive.

#### Scenario: Turning telemetry off drops the stored token

- **WHEN** a user file holds an endpoint and a bearer token and the operator sets `enabled = false` and re-runs `init`
- **THEN** the file holds `LOTAN_TELEMETRY_DISABLED=true` and no endpoint, header or token

### Requirement: config reports the telemetry table without values

`lotan config` SHALL report the `[telemetry]` table's `otlp_endpoint`, `otlp_protocol`, `vault_address`, `vault_secret` and `vault_field` as before, followed by `enabled`, the per-signal endpoints and `*_enabled` keys, `credential_source`, `credential_env`, `credential_file`, `credential_header`, `header_names`, `attribute_keys` and `local_log_max_bytes`.

#### Scenario: The new keys are listed

- **WHEN** the local layer sets `enabled = false` and `credential_env`
- **THEN** `config` shows `enabled` false and `credential_source` env

### Requirement: config never prints header or attribute values

`lotan config` SHALL NOT print a static header value, `credential_prefix` or an attribute value; it SHALL print header names and attribute keys only.

#### Scenario: Header and attribute values stay out of config

- **WHEN** the local layer sets a static header, a `credential_prefix` and an attribute
- **THEN** `config` shows the header name and attribute key and none of their values

### Requirement: `activate` writes the Pi persona settings from the tier ladder
`lotan activate <profile>` SHALL write `.pi/settings.json` in the checkout from the tier ladder (`tiers.Load`), the `[roles]` table of `.lotan/adapters/adapter.toml`, and the `defaultProvider` and `defaultModel` of `.pi/persona-profiles/<profile>.json`; it SHALL ignore every other profile key. It SHALL emit `subagents.agentOverridesByProvider`, a structured per-provider reviewer bindings map consumed by the Lotan Pi extension, and strict `subagents.modelScope.agents` allowlists for every native Pi cross-family reviewer runtime agent (`shachar-review-<provider>-<persona>`, including `anthropic-account-2..10` mirrors for `anthropic`). The command SHALL be offline and SHALL preserve unowned keys of `.pi/settings.json`. `.pi/settings.same-family.json` is no longer required.

#### Scenario: Activating a profile
- **WHEN** `lotan activate claude` runs in a checkout with a valid ladder and profile
- **THEN** `.pi/settings.json` is written, `defaultProvider` and `defaultModel` equal the profile's, and each persona override is its ladder binding on that provider

#### Scenario: An unknown profile
- **WHEN** `lotan activate nope` runs and `.pi/persona-profiles/nope.json` does not exist
- **THEN** the command exits non-zero naming the profile and writes no settings file

#### Scenario: An untiered persona
- **WHEN** a persona of the persona set has no tier assignment in the ladder
- **THEN** the command exits non-zero naming the file and the persona and writes no settings file

#### Scenario: Activate emits native reviewer bindings and strict modelScope entries for google-ai-ultra
- **WHEN** `lotan activate` runs against a tier ladder binding `anthropic` and `google-ai-ultra`
- **THEN** `.pi/settings.json` contains reviewer bindings and `modelScope.agents["shachar-review-google-ai-ultra-review-senior-engineer"]` allowing `google-ai-ultra/gemini-4-neon`

### Requirement: status surfaces active epic closeouts and lifecycle release policy

`lotan status` (text and `--json`) SHALL include active `closeout` state on each matching `drains[]` entry (omitted when absent) and resolved `release` under `lifecycle`. When an epic newly enters `release-failed` or human-gated `awaiting-release-pr`, the conductor SHALL emit one scrubbed WARN notice and, when `[compact].enabled` is true with a live home pane, type one scrubbed fixed-wording alert line once per episode without interpolating tracker or workflow text.

#### Scenario: Status JSON exposes lifecycle release policy and drain closeout

- **WHEN** `.agents/lifecycle.toml` configures `[release] mode = "release-please"` and active drain E has a folded `release-failed` closeout
- **THEN** `lotan --json status` includes `lifecycle.release.value == "release-please"` and `drains[0].closeout.stage == "release-failed"`, and text output renders both

### Requirement: Non-fatal async notification hooks
`lotan` SHALL dispatch bounded-timeout (5s), strictly non-fatal notifications configured under local-only `[notifications]` (`desktop` via argv-safe `osascript`/`notify-send`, HTTPS/loopback `webhook` in `slack`/`teams`/`json` formats via `internal/netutil`, or custom `command` stdin JSON) for subscribed events (`ask`, `pr_ready`, `parked`, `budget_warn`, `budget_exceeded`).

#### Scenario: Unreachable notification webhook never fails `lotan ask`
- **WHEN** `[notifications]` configures a webhook URL that times out or returns HTTP `500` and a worker calls `lotan ask --no-wait --question "Proceed?"`
- **THEN** `lotan ask` still records `input.requested`, emits at most one sanitized warning without printing the webhook URL, and exits `0`

### Requirement: status surfaces resolved lifecycle architecture policy

`lotan status` (text and `--json`) SHALL include the resolved `architecture` policy under `lifecycle` (carrying `path`, optional `guidance`, and `miro` settings with per-field source attribution) whenever lifecycle configuration is present. `lotan verify` SHALL report any invalid `[architecture]` or `[architecture.miro]` declaration as a `lifecycle` finding.

#### Scenario: Status JSON and text expose lifecycle architecture policy

- **WHEN** `.agents/lifecycle.toml` configures `[architecture]` with `path = "ARCHITECTURE.md"` and `[architecture.miro]` in `shared-board` mode with `section = "lotan"`
- **THEN** `lotan --json status` includes `lifecycle.architecture.path.value == "ARCHITECTURE.md"`, `lifecycle.architecture.miro.enabled.value == true`, and `lifecycle.architecture.miro.section.value == "lotan"`, and `lotan status` text renders the `architecture` line under `lifecycle:`

### Requirement: Versioned JSON document schemas and CLI environment variables
Every CLI JSON document schema SHALL use the `lotan.*/v1` prefix (`lotan.drain.status/v1`, `lotan.notify/v1`, `lotan.import/v1`, `lotan.standards.*/v1`, `lotan.{skill,persona,context}.*/v1`, `lotan.bench.*/v1`). CLI inbound environment variables SHALL use `LOTAN_*` only, and legacy `SHACHAR_*` and `TEVEL_*` names SHALL NOT be read.

#### Scenario: `lotan drain status --json` emits `lotan.drain.status/v1`
- **WHEN** an operator runs `lotan drain status --json`
- **THEN** the JSON output carries `"schema": "lotan.drain.status/v1"`

### Requirement: Repository registry (`~/.lotan/repos.json`) and target resolution
Lotan SHALL maintain a private repository index at `~/.lotan/repos.json` (`0600`, atomic `flock`-guarded writes), auto-populated on runtime Git repository access and manageable via `lotan repo list|register|unregister|alias|autostart`. Target resolution SHALL follow `path -> exact repo_key -> alias -> owner/repo -> unique basename` and fail closed (exit `2`) listing every conflicting path on ambiguity.

#### Scenario: Global `--repo` resolves a registered alias, `owner/repo`, or unique basename
- **WHEN** `/work/acme/lotan` is registered with `owner_repo: "acme/lotan"`, `basename: "lotan"`, and alias `"lot"`, and the operator runs `lotan --repo lot status`, `lotan --repo acme/lotan status`, or `lotan --repo lotan status` from outside the repository
- **THEN** each invocation resolves `/work/acme/lotan` and runs `status` against that repository

#### Scenario: Ambiguous basename fails closed
- **WHEN** both `/work/a/app` and `/work/b/app` are registered in `~/.lotan/repos.json` and the operator runs `lotan --repo app status`
- **THEN** the command exits `2` without modifying state and prints both `/work/a/app` and `/work/b/app`

### Requirement: status surfaces resolved lifecycle UX policy and `ux-designer` ownership

`lotan status` (text and `--json`) SHALL include the resolved `ux` policy under `lifecycle` (carrying `surface`, `paths`, `guidance`, `preview_command`, `preview_url`, `verify_command`, and `screenshot_dir`, each with its source layer) whenever lifecycle configuration is present, and SHALL include `ux-designer` under `lifecycle.package_owners` whenever `ux.paths` is non-empty. `lotan verify` SHALL report any invalid `[ux]` declaration as a `lifecycle` finding.

#### Scenario: Status JSON and text expose lifecycle UX policy and package owner

- **WHEN** `.agents/lifecycle.toml` configures `[ux]` with `surface = "web"`, `paths = ["internal/hubui/"]`, and `verify_command = "mise run hubui:verify"`
- **THEN** `lotan --json status` includes `lifecycle.ux.surface.value == "web"`, `lifecycle.ux.paths.value == ["internal/hubui/"]`, `lifecycle.ux.verify_command.value == "mise run hubui:verify"`, and a `lifecycle.package_owners` entry for `ux-designer` with `paths == ["internal/hubui/"]`
- **AND** `lotan status` text renders the `ux [<source>]: ...` line under `lifecycle:` and lists `ux-designer` under `package_owners:`

#### Scenario: Invalid `[ux]` configuration surfaces in `lotan verify`

- **WHEN** `.agents/lifecycle.toml` sets `ux.surface = "native"` and `ux.paths = ["src/ui/"]` without `verify_command`
- **THEN** `lotan verify` exits non-zero and reports a `lifecycle` finding naming `ux.verify_command`

### Requirement: `lotan config --json` projects `refresh.main_sync_timeout_seconds`

`lotan config --json` SHALL include `main_sync_timeout_seconds` inside the `refresh` object matching the effective `[refresh] main_sync_timeout_seconds` setting.

#### Scenario: Default `main_sync_timeout_seconds` appears in `lotan config --json`
- **WHEN** `lotan config --json` runs with no override for `[refresh] main_sync_timeout_seconds`
- **THEN** `.refresh.main_sync_timeout_seconds` is `600`

### Requirement: User-scope `lotan init`, `update`, and `verify` publish `lotan-session-handoff` for `agy`

User-scope `lotan init`, `lotan update` and `lotan verify` SHALL manage `~/.gemini/config/plugins/lotan/skills/lotan-session-handoff/SKILL.md` beside the supervisor skill wrappers. The wrapper SHALL carry the skill's own description, no `disable-model-invocation: true`, no lint-first preamble, and an absolute pointer to `~/.lotan/user-assets/.lotan/skills/lotan-session-handoff.md`. `verify` SHALL flag it when missing or modified.

#### Scenario: User-scope install publishes `lotan-session-handoff` in the `agy` Lotan plugin

- **WHEN** `lotan init --yes` (or `lotan update`) runs at user scope
- **THEN** `~/.gemini/config/plugins/lotan/skills/lotan-session-handoff/SKILL.md` exists carrying `GeneratedMarker`, the skill's frontmatter description, and an absolute pointer to `~/.lotan/user-assets/.lotan/skills/lotan-session-handoff.md`, and `lotan verify` exits `0`

### Requirement: User-scope `lotan install` publishes supervisor skills for `agy`

User-scope `lotan init` and `lotan update` SHALL render generated `SKILL.md` wrappers for `lotan-supervisor` and every `lotan-supervisor-*` plugin skill into `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md`. Each wrapper SHALL carry an absolute pointer to `~/.lotan/user-assets/.lotan/skills/<name>.md`. User-scope `lotan verify` SHALL report stray or removed files under `~/.gemini/config/plugins/lotan/skills/` as `Unexpected`.

#### Scenario: User-scope install places supervisor skill wrappers in the `agy` Lotan plugin

- **WHEN** `lotan init --yes` installs the user scope
- **THEN** generated `SKILL.md` wrappers for `lotan-supervisor` and `lotan-supervisor-*` exist under `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md`, pointing to `~/.lotan/user-assets/.lotan/skills/<name>.md`

### Requirement: `status` surfaces resolved lifecycle `[acceptance]` and `[spec_tests]` policy

`lotan status` (text and `--json`) SHALL include resolved `acceptance` and `spec_tests` objects under `lifecycle` (each field carrying its `value` and `source`) whenever lifecycle configuration is present.

#### Scenario: Status JSON and text expose lifecycle `[acceptance]` and `[spec_tests]`

- **WHEN** `.agents/lifecycle.toml` configures `[acceptance]` and `[spec_tests]`
- **THEN** `lotan --json status` includes `.lifecycle.acceptance` and `.lifecycle.spec_tests` with their resolved values and layer sources
- **AND** `lotan status` text renders `acceptance [<source>]: ...` and `spec_tests [<source>]: ...` lines under `lifecycle:`

### Requirement: Lotan resolves one install scope per invocation

`init`, `update`, `verify`, `activate` and `tiers resolve` SHALL resolve exactly one scope with no flag:
- `source` when the repository root holds a regular `internal/payload/gen/main.go` **and** its `origin` or `upstream` remote is `github.com` `tehomio/lotan`;
- `consumer` for any other Git repository;
- `user` outside a repository.

`init`, `update` and `verify` SHALL accept the hidden, deprecated `--user` anywhere (also inside a repository, with `--repo` or with `$LOTAN_REPO`) as the user scope. They SHALL NOT read the repository those selectors name for scope detection, asset install, verify or update targets, registration, the pending-migration guard or command configuration (configuration comes from the user-global layers only), and SHALL print exactly one deprecation line to stderr (a failing `verify --user` adds one `verify failed:` stderr line naming its refusals and drift counts, so a health probe that reports only stderr shows the cause). The one exemption is the process-wide telemetry export policy resolved at startup before the subcommand is known: it still honours the repository's `[telemetry] enabled = false` opt-out (and its repo-scoped OTLP settings) read-only, so a disabled repository never leaks telemetry to a personal collector; that read never writes, registers or migrates anything, and the `telemetry` report of `init --user` describes only the user-layer configuration it writes, not the effective export policy. `--user` is removed only once no supported release still sends it. `--stealth`, and `--user` on `activate` or `tiers resolve`, SHALL exit `2` before any read or write, naming the plain command; `--stealth` wins over `--user` and prints no deprecation line.

#### Scenario: A forged source marker stays a consumer

- **WHEN** a repository whose `origin` is not `tehomio/lotan` commits `internal/payload/gen/main.go` and a `.lotan/` tree, and `lotan init --yes` runs
- **THEN** the scope is `consumer`, and nothing under the checkout's `.lotan/` is installed, rendered or read as core

#### Scenario: A fork with an upstream remote is the source

- **WHEN** a checkout with the marker has `origin` `github.com/someone/lotan` and `upstream` `github.com/tehomio/lotan`
- **THEN** the scope is `source`

#### Scenario: Source-scope init refuses a refused config layer like consumer init

- **WHEN** `lotan init --yes` runs in the source checkout while a home config layer such as `~/.lotan/overlay/config.toml` is group-readable, or the configuration still does not load once the checkout's core is current
- **THEN** init exits `2` and its stderr names the refused layer or the load error, rather than exiting `0` with only the telemetry reason `config-error`; an unsafe layer is refused before anything is written

#### Scenario: Removed scope flags exit 2

- **WHEN** an operator runs `lotan init --stealth --yes`, `lotan verify --stealth` or `lotan activate --user`
- **THEN** the command exits `2`, writes nothing, and its message names `lotan init` (`lotan verify`, `lotan activate`)

#### Scenario: Deprecated --user selects the user scope anywhere

- **WHEN** `lotan verify --user` or `lotan init --user --yes` runs inside a consumer repository, including one with pending legacy state selected by `--repo` or `$LOTAN_REPO`
- **THEN** the command behaves as in the user scope and exits as it would outside a repository, with `scope` `user` in `--json`
- **AND** it prints one deprecation line to stderr, never refuses on the repository's pending legacy state, and leaves the checkout unchanged, apart from the read-only telemetry opt-out lookup of the process-wide export policy, which can only suppress export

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

### Requirement: `verify` reports leftover committed Lotan assets and misplaced settings

In a consumer repository, `lotan verify` SHALL check the user core (with its absolute references), the rendered root, the user layers and the sandbox posture. It SHALL report a finding (`ok: false`, exit `1`) for each of these:
- tracked generated Lotan assets;
- a committed `.agents/overlay/`;
- Lotan keys in a committed `.pi/settings.json`;
- a lifecycle table in a config layer;
- an unmigrated layer file;
- a per-repository overlay formula.

A legacy home-root user core file kept because the user edited it SHALL be reported as a `legacy-user-core` warning that never changes `ok` or the exit status, in every scope, so the post-update health probe (`verify` or `verify --user`) still passes. Drift of the user core under `~/.lotan/user-assets/` SHALL still exit `1`.

#### Scenario: Leftover generated assets are listed

- **WHEN** a consumer repository tracks `.agents/skills/lotan-build/SKILL.md` with the generated marker, `.agents/overlay/overlay.toml`, and a `[ux]` table in `.agents/lotan.toml`
- **THEN** `lotan --json verify` exits `1` and lists all three, naming `.agents/lifecycle.toml` for the `[ux]` table

#### Scenario: A legacy home-root core is reported

- **WHEN** `~/.lotan/skills/lotan-build.md` exists and differs from every recorded payload
- **THEN** `lotan verify` and `lotan verify --user` keep it, report it as a `legacy-user-core` warning, and exit `0` when nothing else is wrong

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

### Requirement: User-scope installs publish inlined `agy` and Pi persona agents with absolute references

User-scope `init`, `update` and `verify` SHALL install, refresh and verify inlined canonical persona agents at `~/.gemini/config/plugins/lotan/agents/agy-<name>.md` and `$PI_CODING_AGENT_DIR/agents/lotan/<name>.md`. Their core references SHALL be absolute under `~/.lotan/user-assets/.lotan/`. `verify` SHALL flag missing, modified or stray files there, and leave sibling `$PI_CODING_AGENT_DIR/agents/*.md` untouched.

#### Scenario: Init and verify manage both user-scope persona directories

- **WHEN** `lotan init --yes` runs outside a repository with `HOME` and `PI_CODING_AGENT_DIR` set
- **THEN** both directories hold every canonical persona with no repo-relative `.lotan/` file reference, and `lotan verify` exits `0`

#### Scenario: A stray file fails verify while a sibling agent passes

- **WHEN** `$PI_CODING_AGENT_DIR/agents/custom.md` and `$PI_CODING_AGENT_DIR/agents/lotan/stray.md` both exist
- **THEN** `lotan verify` reports `stray.md` as `Unexpected`, exits non-zero, and leaves `custom.md` untouched
