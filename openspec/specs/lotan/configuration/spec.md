# lotan/configuration Specification

## Purpose
The scheduler configuration schema operators set: its keys, defaults and layering, including which tables a committed layer may carry and which are local-only, such as the Go-only `[telemetry]` source table.

## Requirements

### Requirement: Telemetry source table

The scheduler configuration SHALL accept a top-level `[telemetry]` table naming whether telemetry is on, where `lotan init` obtains the credential, where signals are sent and which resource attributes they carry. The table SHALL hold no credential itself (`credential_env` names a variable and `credential_file` names a path), SHALL be read only by the Go scheduler (the retired Python scheduler ignores it), and a table that sets no endpoint SHALL mean no telemetry destination.

#### Scenario: An absent table is no source

- **WHEN** the configuration has no `[telemetry]` table
- **THEN** the configuration loads, reports no telemetry destination and `enabled` is true

#### Scenario: tevel's committed configuration carries no source

- **WHEN** the repository's committed `.agents/lotan.toml` is loaded with no other layer
- **THEN** it reports no telemetry destination

#### Scenario: tevel's four-key table loads unchanged

- **WHEN** the local layer holds `otlp_endpoint`, `vault_address`, `vault_secret` and `vault_field` as today
- **THEN** the configuration loads the same values as before this change, with credential source vault

### Requirement: Telemetry source is local-only
Each `[telemetry]` key except `enabled` and `[telemetry.attributes]` is local-only and SHALL be refused in any committed-layer file naming the key and local layer. `enabled` SHALL resolve by layer order EXCEPT that a committed `[telemetry] enabled = true` SHALL NOT override a user-global `[telemetry] enabled = false`; only per-repo home, env, or `--config` layers may re-enable telemetry.

#### Scenario: A committed table is refused
- **WHEN** the committed `.agents/lotan.toml` sets `telemetry.vault_address` as a table, a dotted key or an inline table, including when the policy file is also named explicitly
- **THEN** the configuration fails to load with an error naming `telemetry.vault_address` and the local layer

#### Scenario: A committed kill switch loads
- **WHEN** the committed `.agents/lotan.toml` sets `enabled = false` under `[telemetry]`
- **THEN** the configuration loads with telemetry disabled

#### Scenario: A local layer turns telemetry off
- **WHEN** the committed layer sets `enabled = true` under `[telemetry]` and the private per-repository home config sets `enabled = false`
- **THEN** the configuration loads with telemetry disabled, because the home config is later in layer order

#### Scenario: The local layer carries the source
- **WHEN** the private, owner-controlled per-repository home config supplies a complete `[telemetry]` table
- **THEN** the configuration loads and reports that telemetry destination

#### Scenario: An operator-selected file with other names is held to the committed-layer rule
- **WHEN** `LOTAN_CONFIG` or `--config` names a file that is not known to have only one name (it has more than one name, or its link count cannot be established) and it sets `telemetry.otlp_endpoint`
- **THEN** the configuration fails to load with an error naming `telemetry.otlp_endpoint` and the local layer, even when the file is not the committed policy

#### Scenario: Committed telemetry kill-switch cannot override user-global opt-out
- **WHEN** `~/.lotan/config.toml` sets `[telemetry] enabled = false` and `.agents/lotan.toml` sets `[telemetry] enabled = true` with no per-repo local override
- **THEN** `config.Load` resolves `telemetry.enabled = false`

#### Scenario: Per-repo local layer may explicitly re-enable telemetry
- **WHEN** `~/.lotan/config.toml` sets `[telemetry] enabled = false` and `~/.lotan/repos/<key>/config.toml` sets `[telemetry] enabled = true`
- **THEN** `config.Load` resolves `telemetry.enabled = true`

### Requirement: A local telemetry source needs a confirmed untracked layer

The automatic machine-local layer SHALL carry a local-only `[telemetry]` key only at the resolved private, owner-controlled path outside checkout-controlled trees, without link redirection. A legacy checkout-local layer SHALL NOT be loaded automatically and SHALL be migrated only when confirmed machine-local, untracked and not an alias of tracked data. A policy alias SHALL be held to the committed-layer rule. Untrusted or malformed input SHALL fail closed without disclosing contents.

#### Scenario: An unconfirmed local layer is refused
- **WHEN** the home-local file is redirected into a checkout or Git cannot confirm the legacy source is untracked
- **THEN** Lotan refuses to load or migrate that source, rather than using it to choose the destination for the operator's session
- **AND** the refusal does not disclose the file's contents

#### Scenario: An unconfirmed local layer may switch telemetry off
- **WHEN** `LOTAN_CONFIG` or `--config` names a symlink or hardlink to the committed `.agents/lotan.toml`, and that file sets only `enabled = false` under `[telemetry]`
- **THEN** the layer is held to the committed-layer rule and the configuration loads with telemetry disabled
- **AND** were that file to set a local-only `[telemetry]` key instead, the load would fail naming the key and the local layer

### Requirement: Telemetry source keys are validated

The `[telemetry]` keys SHALL be: `enabled` (bool, default true); `otlp_endpoint` and the per-signal `traces_endpoint`, `metrics_endpoint` and `logs_endpoint`; `traces_enabled`, `metrics_enabled` and `logs_enabled` (bool, default true); `otlp_protocol` (`http/protobuf`, the default, or `grpc`); `vault_address` (absolute `https` URL with a host), `vault_secret` (`^[A-Za-z0-9_][A-Za-z0-9_./-]*$`) and `vault_field` (`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`), so neither can begin with `-`; `credential_env` (an environment variable name); `credential_file` (an absolute path); `credential_header` (default `Authorization`); `credential_prefix` (default `Bearer `); `[telemetry.headers]` (static headers, string to string); `[telemetry.attributes]`; and `local_log_max_bytes` (integer >= 0, default 104857600, 0 writes nothing). Each endpoint key SHALL be an absolute URL with a host, no user info and no control, bidi control, other format (Cf) or U+2028/U+2029 character, with scheme `https`, or `http` only to a loopback host (`localhost`, a canonical 127.x.x.x literal or `[::1]`). The credential source SHALL be inferred: vault (`vault_address`, `vault_secret` and `vault_field`, all three or none), env (`credential_env`) or file (`credential_file`), at most one, or none. A credential source, `credential_header`, `credential_prefix` or a static header with no endpoint SHALL be refused; an endpoint alone is valid. A static header whose name equals `credential_header` ignoring ASCII case SHALL be refused when a credential source is set. A violation SHALL fail the load naming the key, never echoing the value.

#### Scenario: An unsupported protocol is refused

- **WHEN** a `[telemetry]` table sets `otlp_protocol = "http/json"`
- **THEN** the configuration fails to load with an error naming `telemetry.otlp_protocol`

#### Scenario: A plain-http endpoint is refused

- **WHEN** a `[telemetry]` table sets an `http` `traces_endpoint` whose host is not a loopback host
- **THEN** the configuration fails to load with an error naming `telemetry.traces_endpoint`

#### Scenario: A loopback collector needs no credential

- **WHEN** a `[telemetry]` table sets only `otlp_endpoint = "http://127.0.0.1:4318"`
- **THEN** the configuration loads with that destination and no credential source

#### Scenario: Two credential sources are refused

- **WHEN** a `[telemetry]` table sets `credential_env` and `credential_file`
- **THEN** the configuration fails to load with an error naming both keys

#### Scenario: A partial table is refused

- **WHEN** a `[telemetry]` table sets `otlp_endpoint`, `vault_address` and `vault_field` and no `vault_secret`
- **THEN** the configuration fails to load with an error naming `telemetry.vault_secret`

#### Scenario: A credential without a destination is refused

- **WHEN** a `[telemetry]` table sets `credential_env` and no endpoint
- **THEN** the configuration fails to load with an error naming `telemetry.credential_env`

#### Scenario: A static header may not shadow the credential header

- **WHEN** a `[telemetry]` table sets a credential source and `[telemetry.headers]` holds `authorization` while `credential_header` is the default
- **THEN** the configuration fails to load with an error naming that header key

### Requirement: The [multiplexer] table (R1)
`[multiplexer]` SHALL accept `backend` (`"auto"`, `"zellij"`, `"herdr"`, `"herdr-core"`, `"tmux"`, or `"headless"`, default `"auto"`) and `panes_per_tab` (integer 1..16, default 2; ignored on zellij and headless). Unknown backend values (such as `"screen"`), out-of-range `panes_per_tab`, and unknown keys SHALL be refused at load.

#### Scenario: Defaults and validation
- **WHEN** no `[multiplexer]` table is configured
- **THEN** the effective configuration has `backend = "auto"` and `panes_per_tab = 2`, and `lotan config show` prints both
- **AND** `backend = "screen"` is refused naming `auto`, `zellij`, `herdr`, `herdr-core`, `tmux`, and `headless`, `panes_per_tab = 0` is refused, and an unknown key under `[multiplexer]` is refused

#### Scenario: herdr-core is accepted
- **WHEN** `[multiplexer] backend = " Herdr-Core "` is configured
- **THEN** the configuration loads with `backend = "herdr-core"`

#### Scenario: tmux and headless are accepted
- **WHEN** `[multiplexer] backend` is `"tmux"` or `"headless"`
- **THEN** configuration loads with that canonical backend

### Requirement: The --multiplexer flag (R2)
The global `--multiplexer` flag SHALL accept `auto|zellij|herdr|herdr-core|tmux|headless` and override `[multiplexer] backend` for one invocation. On `herdr-core` and `headless`, `--session` and `[zellij] session` SHALL be accepted without error and ignored.

#### Scenario: The flag overrides the configuration
- **WHEN** `[multiplexer] backend = "zellij"` is configured and `--multiplexer herdr` is passed
- **THEN** the invocation drives herdr

#### Scenario: herdr-core ignores the session
- **WHEN** `--multiplexer herdr-core --session work` is passed and `[zellij] session` is set
- **THEN** the invocation drives herdr-core without error
- **AND** no hc command receives the session name

#### Scenario: Headless flag ignores session without error
- **WHEN** `--multiplexer headless --session work` is passed
- **THEN** the invocation drives the headless backend without error

### Requirement: The committed policy stays loadable by the previous binary (R3)

The committed `.agents/lotan.toml` SHALL document the `[multiplexer]` table in comments only, so that a binary predating this change still loads it.

#### Scenario: Rollback loads the policy

- **WHEN** a binary built before this change loads the committed `.agents/lotan.toml`
- **THEN** it loads without an unknown-section refusal

### Requirement: Research command key
`[worker]` SHALL accept `research_command`, an argv list, default empty. Like `command`, it is a harness binding set in the local layer and not in the committed one, and SHALL accept `{model}` and `{effort}` placeholders resolved from `[worker] research_persona` for the Research pane's chosen provider. `lotan config` SHALL print it, and the worker prompt fingerprint SHALL cover it.

#### Scenario: Round trip
- **WHEN** the local layer sets `research_command`
- **THEN** `lotan config` prints it, and changing it changes the worker prompt fingerprint

#### Scenario: Research command with model and effort placeholders
- **WHEN** `[worker] research_command` includes `{model}` and `{effort}`
- **THEN** configuration validation accepts the command and the scheduler expands both placeholders from the resolved Research persona binding

### Requirement: Worker command model placeholder

`[worker] command` SHALL accept the `{model}` placeholder, expanded at Build pane start to the model of the persona `[worker] orchestrator_persona` names, on the pane persona's route. `{model}` SHALL remain an unknown placeholder for `[worker] research_command`.

#### Scenario: Placeholder accepted

- **WHEN** the local layer's `[worker] command` contains `{model}`
- **THEN** configuration loads and a Build pane's argv carries the orchestrator persona's resolved model in its place

### Requirement: Retired usage probe keys are warned about and ignored

Loading configuration SHALL accept retired `[usage]` keys `endpoint`, `timeout_seconds` and `halted_poll_seconds` in any layer, warn once per key present naming `usage.<key>` without its value, and ignore them. `lotan config` SHALL NOT print them. `usage.poll_seconds` SHALL govern the normal writer/follower usage pass cadence, with its existing 30-second floor; provider cooldown can defer requests.

#### Scenario: A retired key is present
- **WHEN** a `[usage]` table sets `timeout_seconds = 0`
- **THEN** loading succeeds, one warning names `usage.timeout_seconds` without its value, and `lotan config` does not print it

#### Scenario: A committed layer setting a retired key still loads
- **WHEN** the committed layer sets `usage.endpoint`
- **THEN** loading succeeds with one warning naming `usage.endpoint`, instead of refusing it as a local-only key

#### Scenario: The cadence applies to the loop's role
- **WHEN** subscription usage is enabled
- **THEN** the writer samples subject to provider cooldown and followers re-read the shared snapshot at the ordinary usage cadence, not the obsolete failover cache

### Requirement: Worker command effort placeholder

`[worker] command` SHALL accept the `{effort}` placeholder (documented use: `--thinking {effort}`), expanded at Build pane start to the binding `thinking` of the persona `[worker] orchestrator_persona` names, on the pane persona's route. `{effort}` SHALL remain an unknown placeholder for `[worker] research_command`, and no configuration key SHALL supply a default effort.

#### Scenario: Placeholder accepted

- **WHEN** the local layer's `[worker] command` contains `--thinking {effort}`
- **THEN** configuration loads and a Build pane's argv carries the orchestrator persona's resolved effort in its place

### Requirement: Worker orchestrator persona key

`[worker]` SHALL accept `orchestrator_persona`, the persona whose binding every Build pane's `{model}` and `{effort}` come from, with built-in default `build-orchestrator`. The value SHALL be a persona name matching `^[a-z0-9][a-z0-9-]*$`, never a model; an empty or non-matching value SHALL be refused at load with an error naming the key. It is exposed as `Config.Worker.OrchestratorPersona`.

#### Scenario: Default

- **WHEN** no layer sets `orchestrator_persona`
- **THEN** the effective value is `build-orchestrator`

#### Scenario: Invalid value refused

- **WHEN** a local layer sets `orchestrator_persona` to an empty string or to a value containing `/`
- **THEN** loading fails with an error naming `[worker] orchestrator_persona`

### Requirement: Worker fallback persona key is retired

`[worker] fallback_persona` is retired. A layer that defines it SHALL load: any value SHALL be accepted and never validated, it SHALL have no effect on any pane, it SHALL NOT be reported as an unknown key, and each configuration file that defines it SHALL produce exactly one warning line naming `[worker] fallback_persona`, as the retired `[usage]` keys do.

#### Scenario: Existing local config keeps loading

- **WHEN** the local layer sets `fallback_persona = "mid-engineer"`
- **THEN** configuration loads, one warning names `[worker] fallback_persona`, and no Build pane's persona, model or effort depends on it

#### Scenario: Former invalid value is not refused

- **WHEN** a local layer sets `fallback_persona` to a value containing `/`
- **THEN** loading succeeds with the same single warning

### Requirement: Telemetry resource attributes are layer-classed

`[telemetry.attributes]` SHALL map keys to string values. Attributes from a layer held to the committed-layer rule (the committed policy, or an operator-selected file that is it under another name or not known to have only one name) SHALL be committed-class; those from the private home config or any other operator-selected layer SHALL be local-class. A key in both classes SHALL be reported only as local-class: a local attribute may override lotan's own, a committed one may only add.

#### Scenario: A committed attribute is committed-class
- **WHEN** the committed `.agents/lotan.toml` sets `team = "platform"` under `[telemetry.attributes]`
- **THEN** the configuration loads with `team` as a committed-class attribute

#### Scenario: A local attribute wins over the committed one
- **WHEN** the committed layer and the private per-repository home config both set `team` under `[telemetry.attributes]`
- **THEN** `team` is reported only as a local-class attribute with the home config's value

### Requirement: Telemetry resource attributes are bounded

The merged `[telemetry.attributes]` SHALL hold at most 16 keys across both layer classes; each key SHALL match `^[A-Za-z][A-Za-z0-9._-]{0,127}$`; each value SHALL be a string of 1 to 128 bytes on one line with no control, format, line-separator or paragraph-separator code point. A violation SHALL fail the load naming the key, never the value.

#### Scenario: Too many attributes are refused

- **WHEN** the layers together set 17 distinct keys under `[telemetry.attributes]`
- **THEN** the configuration fails to load naming `telemetry.attributes`

#### Scenario: A bad value is refused without echo

- **WHEN** an attribute value holds a newline
- **THEN** the configuration fails to load naming that attribute key and not printing the value

### Requirement: Home-scoped configuration and default state

Lotan SHALL keep machine-local configuration and default runtime state under `~/.lotan/repos/<hash>/` (Git common-directory identity), and per-repository user layers under `~/.lotan/overlay/repos/<key>/`. Precedence SHALL be built-ins < `~/.lotan/overlay/config.toml` < `~/.lotan/config.toml` < committed `.agents/lotan.toml` < `~/.lotan/overlay/repos/<key>/config.toml` < `~/.lotan/repos/<hash>/config.toml` < `LOTAN_CONFIG` < `--config`. Unsafe home-side files SHALL be refused.

#### Scenario: Two worktrees and a separate clone

- **WHEN** linked worktrees and a separate clone of the same remote load configuration
- **THEN** the worktrees share machine-local config and default runtime state, the clone uses its own `~/.lotan/repos/<hash>/` but the same `~/.lotan/overlay/repos/<key>/`, and each loads committed policy from its selected checkout

#### Scenario: Multiple layers supply a value

- **WHEN** a value is set in multiple layers
- **THEN** the precedence is built-ins < `~/.lotan/overlay/config.toml` < `~/.lotan/config.toml` < committed policy < `~/.lotan/overlay/repos/<key>/config.toml` < `~/.lotan/repos/<hash>/config.toml` < `LOTAN_CONFIG` < `--config`, with existing relative-path interpretation preserved

#### Scenario: An explicit state path is set

- **WHEN** an operator sets `state_dir`, `LOTAN_SCHEDULER_STATE_DIR` or `--state-dir`
- **THEN** `--state-dir` wins over the environment override, which wins over effective TOML, which wins over the default; the machine-local config and user-wide usage paths are unchanged

#### Scenario: Path inspection

- **WHEN** the operator requests `lotan config --paths`
- **THEN** it reports resolved paths, including the user layer directories, and pending migration status, read-only, without reading the writer selector or printing file contents
- **AND** a pending migration is reported without guessing an effective state directory

#### Scenario: User-global defaults apply across repositories and yield to repo and home-local layers

- **WHEN** `~/.lotan/overlay/config.toml` sets `[worker.env_policy] mode = "scrub"` and `[worktree] sweep_grace_days = 14`, and a repository's `~/.lotan/overlay/repos/<key>/config.toml` sets `sweep_grace_days = 3`
- **THEN** `config.Load` resolves `worker.env_policy.mode = "scrub"` and `worktree.sweep_grace_days = 3`

#### Scenario: Unsafe user-global config file is refused

- **WHEN** `~/.lotan/config.toml` or `~/.lotan/overlay/config.toml` is a symbolic link or is group- or world-readable
- **THEN** `config.Load` fails with a configuration error naming the path and the refusal rule, without decoding its bytes

#### Scenario: Shareable and machine layers compose

- **WHEN** `~/.lotan/overlay/config.toml` sets `[usage] auth_keys = ["anthropic"]` and `~/.lotan/repos/<hash>/config.toml` sets `[worker] command`
- **THEN** the loaded configuration carries both, and the machine layer wins a key both define

### Requirement: Attended migration of legacy Lotan configuration and state

Lotan SHALL refuse normal cutover while unmigrated checkout-local configuration, legacy default runtime state or an unfinished migration exists. Migration SHALL require a path-only preview, positive attended confirmation and stopped loops and serves. It SHALL retain recoverable originals, use private destinations and never merge, overwrite or silently fall back to legacy data. Init SHALL seed only the trusted home-local layer.

#### Scenario: Unsafe cutover refuses
- **WHEN** migration detects liveness, ambiguous linked-worktree sources, unsafe locations or occupied destinations
- **THEN** it does not switch state and reports an actionable error without echoing contents

#### Scenario: Interrupted migration
- **WHEN** interruption leaves a transaction unfinished
- **THEN** normal cutover refuses and attended retry or rollback uses the transaction evidence without replacing existing data

#### Scenario: State was written after migration
- **WHEN** the operator attempts rollback after the new scheduler has written data
- **THEN** rollback preserves new data and stops rather than merging or overwriting state where recovery is ambiguous

### Requirement: Usage billing mode key

The `[usage]` table SHALL accept `mode` (`subscription` or `api`) in local layers only; a committed `.agents/lotan.toml` setting `usage.mode` SHALL be refused before decode naming `usage.mode` and the local layer. Omitting `mode` defaults to `subscription`; invalid values fail naming `usage.mode`. The rest of `[usage]` validates in both modes with `auth_keys` order preserved, and `lotan config` shows `mode` / `usage.mode` (never `enabled`).

#### Scenario: An omitted mode is subscription
- **WHEN** no configuration layer sets `mode` under `[usage]`
- **THEN** the configuration loads in subscription billing mode

#### Scenario: The local layer selects API mode
- **WHEN** the home-local layer sets `mode = "api"` under `[usage]`
- **THEN** the configuration loads in API billing mode

#### Scenario: Committed usage.mode is refused
- **WHEN** the committed `.agents/lotan.toml` sets `[usage] mode = "subscription"` or `"api"`
- **THEN** `config.Load` refuses the committed layer before decode naming `usage.mode` and the home-local config path

#### Scenario: An unknown mode is refused
- **WHEN** a local layer sets `mode = "metered"` under `[usage]`
- **THEN** the configuration fails to load with an error naming `usage.mode`

#### Scenario: API mode still validates the section
- **WHEN** a local layer sets `mode = "api"` and an invalid `poll_seconds` under `[usage]`
- **THEN** the configuration fails to load exactly as it would in subscription billing mode

#### Scenario: The config command shows the mode
- **WHEN** the operator runs `lotan config` with local `[usage] mode = "api"`
- **THEN** its `[usage]` table shows `mode` as `api`, its JSON form carries `usage.mode` as `api`, and neither shows `enabled`

### Requirement: Usage enabled key is retired

The `[usage]` key `enabled` SHALL be retired: in any configuration layer and with any value it SHALL be accepted, SHALL produce one warning per layer that sets it, naming `usage.enabled` and pointing at `usage.mode` without printing the value, and SHALL have no effect on the billing mode or on any other setting.

#### Scenario: A committed layer still setting enabled loads
- **WHEN** the committed layer sets `enabled = false` under `[usage]` and no layer sets `mode`
- **THEN** the configuration loads in subscription billing mode with one warning naming `usage.enabled`

#### Scenario: enabled never overrides the mode
- **WHEN** the local layer sets `enabled = true` and `mode = "api"` under `[usage]`
- **THEN** the configuration loads in API billing mode with one warning naming `usage.enabled`

### Requirement: Worktree sweep keys

`[worktree]` SHALL accept committable sweep and artifact-stripping keys: `sweep_enabled` (bool, default `true`), `sweep_grace_days` (whole days, default `1`), `sweep_ref_retention_days` (whole days, default `30`), `strip_artifacts_enabled` (bool, default `true`), and `artifact_dirs` (12 default single-segment basenames). Loading SHALL refuse negative day counts and unsafe `artifact_dirs` entries. `remove_on_archive` keeps its meaning and default; `lotan config` prints all keys (`[]` for empty slices).

#### Scenario: Defaults

- **WHEN** no layer sets the `[worktree]` sweep or artifact-stripping keys
- **THEN** configuration loads with `sweep_enabled = true`, `sweep_grace_days = 1`, `sweep_ref_retention_days = 30`, `strip_artifacts_enabled = true`, and the 12 default `artifact_dirs` basenames (`target`, `node_modules`, `.venv`, `.gradle`, `dist`, `build`, `.next`, `.nuxt`, `__pycache__`, `.pytest_cache`, `.mypy_cache`, `.ruff_cache`), and `lotan config` prints them

#### Scenario: Negative day value refused

- **WHEN** a layer sets `sweep_grace_days` or `sweep_ref_retention_days` below zero
- **THEN** loading fails with a configuration error naming the key

#### Scenario: Unsafe `artifact_dirs` entry refused

- **WHEN** a layer sets `worktree.artifact_dirs` containing an empty string, path separator (`/` or `\`), glob metacharacter (`*?[]`), control character, `.`, `..`, or `.git`
- **THEN** loading fails with a configuration error naming `worktree.artifact_dirs`

#### Scenario: Zero days

- **WHEN** a layer sets `sweep_grace_days = 0`
- **THEN** configuration loads and dirty closed-bead trees and retired molecule roots are eligible for sweep at once

#### Scenario: Sweep disabled

- **WHEN** a layer sets `sweep_enabled = false`
- **THEN** the loop runs no worktree sweep, and `lotan worktrees` still lists and, with `--apply`, sweeps

### Requirement: Top tier pointer

`[top_tier]` SHALL accept `tier`, the name of the tier whose personas are frontier, with built-in default `frontier`; a value that does not match `^[a-z0-9][a-z0-9-]*$` SHALL be refused at load with an error naming `[top_tier] tier`. `tier` SHALL be the only key that chooses the top tier.

#### Scenario: Default top tier

- **WHEN** no layer sets `[top_tier] tier` and the ladder defines `frontier`
- **THEN** the top tier is `frontier`

#### Scenario: A layer chooses the top tier

- **WHEN** a layer sets `[top_tier] tier = "capable"` and the ladder defines `capable`
- **THEN** the top tier is `capable`

### Requirement: Top tier deprecated alias

`[top_tier] frontier_persona` SHALL be a retired key: loading SHALL still parse it in every layer and SHALL NOT refuse it as an unknown key, SHALL write one warning for each layer that sets it, naming that layer's file and saying the key is ignored, and SHALL ignore its value, which never chooses the top tier and is never validated.

#### Scenario: Deprecated alias

- **WHEN** no layer sets `[top_tier] tier` and one layer sets `frontier_persona = "principal-architect"`, which the ladder assigns to tier `capable`
- **THEN** loading succeeds, writes one warning naming that layer's file, and the top tier is `frontier`

#### Scenario: One warning per layer

- **WHEN** two layers each set `[top_tier] frontier_persona`
- **THEN** loading writes two warnings, each naming its own layer's file

### Requirement: Top tier is checked against the tier ladder

When the tier ladder defines at least one tier, loading SHALL refuse a top tier the ladder does not define, naming `[top_tier] tier` and the tier. When the tier ladder defines no tier, as in a checkout with no adapter manifest, there is no top tier and nothing is refused.

#### Scenario: Undefined top tier refused

- **WHEN** a layer sets `[top_tier] tier = "apex"` and no ladder layer defines `apex`
- **THEN** loading fails with an error naming `[top_tier] tier` and `apex`

#### Scenario: No tier ladder

- **WHEN** the tier ladder defines no tier, as in a checkout with no adapter manifest
- **THEN** loading accepts any well-formed `[top_tier]` and succeeds

### Requirement: Per-tier spawn budget

`[spawn_budget]` SHALL accept a `[spawn_budget.tiers]` table mapping a tier name to seconds, merged key by key across layers like `[spawn_budget.personas]`. A key SHALL match `^[a-z0-9][a-z0-9-]*$` and a value SHALL be finite and above 0. Loading SHALL refuse a `[spawn_budget.tiers]` key that the tier ladder does not define, naming the key; refusals never name the value.

#### Scenario: Tier budget merges across layers

- **WHEN** the committed layer sets `[spawn_budget.tiers] capable = 4000` and the local layer sets `[spawn_budget.tiers] efficient = 1800`
- **THEN** both entries are in effect

#### Scenario: Undefined tier key refused

- **WHEN** a layer sets `[spawn_budget.tiers] apex = 9000` and no ladder layer defines `apex`
- **THEN** loading fails with an error naming `spawn_budget.tiers.apex`

### Requirement: Fleet providers are bound by the tier ladder
When the tier ladder defines tiers, config load SHALL refuse any `[usage] auth_keys` provider unbound by the ladder or incompatible with `[worker] harnesses`. `"agy-gemini"` and `"agy-claude"` SHALL validate against 4-layer `agy-tiers.toml`, with unset `auth_keys` defaulting to `["agy-gemini", "agy-claude"]` for `["agy"]` (or `["agy-gemini", "anthropic"]` when `["agy", "pi"]` leads with `agy`). Retired `"antigravity-gemini"` SHALL be refused with migration guidance to `"google-ai-ultra"`.

#### Scenario: Unbound fleet provider refused
- **WHEN** `auth_keys = ["anthropic", "google"]` and no tier binds `google`
- **THEN** loading fails with an error naming `auth_keys` and `google`

#### Scenario: Retired antigravity-gemini in auth_keys is refused
- **WHEN** `[usage] auth_keys` contains `"antigravity-gemini"`
- **THEN** configuration loading fails with a `KindConfig` error naming `"antigravity-gemini"` and `"google-ai-ultra"`

#### Scenario: Native google-ai-ultra validates directly against the tier ladder
- **WHEN** `[usage] auth_keys` contains `"google-ai-ultra"` and the tier ladder defines `google-ai-ultra` bindings
- **THEN** configuration validation succeeds without rewriting the provider to `"anthropic"`

#### Scenario: Agy worker defaults and validates `agy-gemini` and `agy-claude` against `agy-tiers.toml`
- **WHEN** `[worker] harness = "agy"` loads without an explicit `[usage] auth_keys`
- **THEN** `cfg.Usage.AuthKeys` defaults to `["agy-gemini", "agy-claude"]` and validates both families against the layered `agy-tiers.toml` ladder

### Requirement: Selection mode key

Loading configuration SHALL read `[selection] mode` from any layer under the ordinary layer precedence, accepting `legacy` and `drains` (trimmed, case-insensitive) and refusing any other value as a configuration error naming `[selection] mode`. Until the contract phase an unset key SHALL mean `legacy`, today's admission, with no added output. After the contract phase an unset key SHALL mean `drains`, and `mode = "legacy"` SHALL load with one warning and be ignored. The mode predicate and the resolved single-fleet identity SHALL be read through one configuration API.

#### Scenario: Unset mode before contract
- **WHEN** no layer sets `[selection] mode` on an expand-phase binary
- **THEN** the configuration resolves to legacy mode and loading prints nothing it did not print before

#### Scenario: Unknown mode value
- **WHEN** a layer sets `mode = "backlog"`
- **THEN** loading fails with a configuration error naming `[selection] mode`

#### Scenario: Legacy after contract
- **WHEN** a layer sets `mode = "legacy"` on a contract-phase binary
- **THEN** loading succeeds with one warning and the configuration resolves to drains mode

### Requirement: Retired selection and fleet keys are warned about and ignored

In drains mode, loading SHALL accept `[selection] include_labels`, `domain`, `domain_dimension` and `require_domain`, every `[[fleets]]` table and `[fleet]` in any layer, warn once per key present naming the key and its layer without its value, and ignore them, including when the mode is set by a different layer than the key. The configuration SHALL then resolve to exactly one fleet that owns every run and stamps no domain. A retired key SHALL never be a load error because of its retirement or because it disagrees with another retired key.

#### Scenario: Retired keys in drains mode
- **WHEN** the committed layer sets `mode = "drains"` and a home-local layer declares two `[[fleets]]` rows and `[selection] domain`
- **THEN** loading succeeds with one warning per retired key and the configuration has one fleet and no domain

### Requirement: Lifecycle release confirmation table

`lifecycleconfig` SHALL support `[release]` (`mode`: `none` | `release-please` | `workflow` | `command`, `allowed`, `release_pr_merge`: `auto` | `human`, `workflow_name`, `workflows`, `command`, `timeout_minutes` `1..240`). `release.command` and `release.mode = "command"` SHALL be strictly local-only (refused in `.agents/lifecycle.toml` and repo-backed `.lotan/adapters/lifecycle.toml` without echoing the command); `"command"` in `release.allowed` SHALL also be refused in `.agents/lifecycle.toml`.

#### Scenario: Default core lifecycle resolves release mode `none`

- **WHEN** a repository defines no `.agents/lifecycle.toml`
- **THEN** `lifecycleconfig.Resolve` returns `release.mode = "none"`, `release.release_pr_merge = "auto"`, and `release.timeout_minutes = 45` with source `core`

#### Scenario: Repository overrides release mode to `release-please`

- **WHEN** `.agents/lifecycle.toml` sets `[release]` with `mode = "release-please"`, `release_pr_merge = "auto"`, and `workflow_name = "release-please"`
- **THEN** `lifecycleconfig.Resolve` returns those values with source `repo` and `lotan verify` passes

#### Scenario: Committed lifecycle cannot configure command-mode release

- **WHEN** `.agents/lifecycle.toml` or repo-backed `.lotan/adapters/lifecycle.toml` sets `release.mode = "command"` or `release.command = "echo hi"`, or `.agents/lifecycle.toml` includes `"command"` in `release.allowed`
- **THEN** `lifecycleconfig.ResolveLayered` and `ResolveReleaseLayered` fail closed naming the file, the offending key, and `~/.lotan/overlay/repos/<key>/lifecycle.toml`, without echoing the command text

#### Scenario: Home-local lifecycle configures command-mode release

- **WHEN** `~/.lotan/overlay/repos/<key>/lifecycle.toml` (`0600`) sets `[release] mode = "command"` and `command = "probe"`
- **THEN** `lifecycleconfig.ResolveLayered` and `ResolveReleaseLayered` succeed with `release.mode = "command"` and `release.command` sourced from `home-local`

#### Scenario: Workflow mode without workflows is refused

- **WHEN** `.agents/lifecycle.toml` sets `[release]` with `mode = "workflow"` and omits `workflows`
- **THEN** `lifecycleconfig.Resolve` fails naming `release.workflows` and `lotan verify` reports a lifecycle finding

#### Scenario: Out-of-range timeout is refused

- **WHEN** `.agents/lifecycle.toml` sets `[release]` with `timeout_minutes = 0` or `241`
- **THEN** `lifecycleconfig.Resolve` fails naming `release.timeout_minutes`

### Requirement: Per-epic release label narrowing

`lifecycleconfig.Resolve` SHALL accept per-bead `release:<token>` labels: mode tokens (`none`, `release-please`, `workflow`, `command`) SHALL narrow `release.mode` with source `label` only when in `release.allowed`, and merge-policy tokens (`auto`, `human`) SHALL override `release.release_pr_merge` with source `label`. Conflicting mode labels or conflicting merge-policy labels SHALL be refused, while combining one mode label with one merge-policy label SHALL succeed.

#### Scenario: Per-epic `release:human` requires human Release Please merge

- **WHEN** `.agents/lifecycle.toml` sets `mode = "release-please"` and `release_pr_merge = "auto"`, and epic `lotan-abc` carries label `release:human`
- **THEN** `lifecycleconfig.Resolve` returns `release.mode = "release-please"` (source `repo`) and `release.release_pr_merge = "human"` (source `label`)

#### Scenario: Disallowed release mode label is refused

- **WHEN** `.agents/lifecycle.toml` sets `allowed = ["release-please"]` and an epic carries label `release:none`
- **THEN** `lifecycleconfig.Resolve` returns an error stating `release` label `"none"` is not allowed

#### Scenario: Conflicting release policy labels are refused

- **WHEN** an epic carries both `release:auto` and `release:human`
- **THEN** `lifecycleconfig.Resolve` returns a conflicting `release` label error

### Requirement: Local-only security trust boundary

A committed `.agents/lotan.toml` SHALL use an explicit committable-key allowlist (default-deny: every non-allowlisted or future key, including all `disk.*` keys, is local-only and SHALL fail `config.Load` before decode with exit code `2`, naming the file, key without value, and `~/.lotan/repos/<key>/config.toml`). Empty table headers and retired keys SHALL keep their existing behavior: a retired key or table, such as `[repo] mode`, is warned once per layer and ignored, never refused.

#### Scenario: Committed repo config cannot weaken workstation security or spend controls

- **WHEN** `.agents/lotan.toml` defines any non-allowlisted key (including `state_dir`, `disk.*`, `worker.{harness,command,research_command,wrapper,env}`, `worker.{env_policy,sandbox,limits}.*` (including `worker.sandbox.proxy` and `worker.sandbox.allow_credential_paths`), `worktree.{enabled,root,name_template,copy_paths,setup_commands}`, `compact.*`, `forge.{host,token_env}`, `guardrails.*`, `zellij.{max_panes,session}`, `multiplexer.*`, `usage.{mode,auth_file,auth_key,api_budget.*}`, `tracker.external.*`, `server.*`, `update.*`, `supervisor.*`, `notifications.*`, or non-allowlisted `telemetry.*`)
- **THEN** `config.Load` refuses the committed layer before decode with exit code `2`, naming the offending key and `~/.lotan/repos/<key>/config.toml` without echoing its value

#### Scenario: Allowlisted policy keys remain committable

- **WHEN** `.agents/lotan.toml` sets `poll_interval_seconds`, `[git] merge_strategy`, `[forge.review_loop] mode`, `[worktree] epic_branch_template`, `[worktree] strip_artifacts_enabled`, `[worktree] artifact_dirs = ["target", "out"]`, `[selection] exclude_labels`, `[stall] grace_seconds`, `[prompts]` relative repo globs, and `[telemetry] enabled = false`
- **THEN** `config.Load` succeeds

#### Scenario: Committed repo config cannot declare alert sources

- **WHEN** `.agents/lotan.toml` defines `[supervisor.alerts.sources.ops]` (as a table, dotted key, or inline table)
- **THEN** `config.Load` refuses the committed layer before decode naming the key and the local layer without echoing values

### Requirement: Hardened `[server]` and decoupled `[update] auto_update` defaults
Built-in `[server]` defaults SHALL be `enabled = false`, `auto_start = false`, `address = "127.0.0.1:7420"`, and `token_file = "~/.lotan/server.token"`. Built-in `[update]` SHALL provide local-only `auto_update` defaulting to `false`, decoupled from `[reload] enabled`. All empty slices and maps in `lotan config` JSON SHALL render as `[]`/`{}`, never `null`.

#### Scenario: Reload stays enabled without automatic GitHub binary updates
- **WHEN** a release-build conductor runs with `[reload] enabled = true` and default `[update] auto_update = false`
- **THEN** local source/binary reload watching runs normally while the hourly GitHub release watch does not execute

### Requirement: Extended `lifecycle.toml` review policy, declarative hooks, and multi-layer resolution

`lifecycleconfig` SHALL compose `Core` → `Global` → `Repo` → `HomeLocal` → `Label` with `[review]` (`stance`, `rounds`, `extra_personas`) and `[hooks]` (`pre_intake`, `pre_review`, `pre_pr`, `pre_merge`). Home lifecycle files SHALL open via `fspath.OpenPrivateRegular`. `Repo` SHALL only tighten `Global` `terminal_gate` and `review` (`stance`/`rounds`), while `HomeLocal` retains full override power.

#### Scenario: Multi-layer lifecycle hooks compose across global, repo, and home-local layers
- **WHEN** `~/.lotan/overlay/lifecycle.toml` (`0600`) declares a `pre_intake` `ask` hook and `.agents/lifecycle.toml` declares a `pre_pr` `command` hook and `[review] stance = "enterprise"`
- **THEN** `lifecycleconfig.ResolveLayered` returns both hooks in layer order, `review.stance = "enterprise"`, and defaults `review.rounds = 1` without executing any hook command

#### Scenario: Committed repo lifecycle cannot weaken user-global terminal gate or review policy
- **WHEN** `~/.lotan/overlay/lifecycle.toml` (`0600`) sets `[terminal_gate] default = "draft-pr"`, `[review] stance = "regulated"`, and `rounds = 3`, and `.agents/lifecycle.toml` sets `[terminal_gate] default = "merged-pr"`, `[review] stance = "pragmatic"`, and `rounds = 1`
- **THEN** `lifecycleconfig.ResolveLayered` keeps `terminal_gate = "draft-pr"`, `review.stance = "regulated"`, and `review.rounds = 3` (all sourced from `global`), while a stricter `.agents/lifecycle.toml` (`commit`) or an explicit `~/.lotan/overlay/repos/<key>/lifecycle.toml` override still applies

#### Scenario: Insecure home lifecycle file fails closed
- **WHEN** `~/.lotan/overlay/lifecycle.toml` or `~/.lotan/overlay/repos/<key>/lifecycle.toml` has mode `0644` or is a symlink
- **THEN** `lifecycleconfig.ResolveLayered` fails closed naming the file

### Requirement: Corporate git hygiene, forge, and repository mode tables

`config.Load` SHALL accept `[worktree] epic_branch_template`, `[git]` (`merge_strategy`, `commit_signing`, `signoff`, `co_authored_by`, `pr_title_template`), and `[forge]` (`type`, local-only `host` and `token_env`, and `[forge.review_loop]`). Any remaining `[repo]` table (`mode`) is retired: warned once per layer and ignored, never refused.

#### Scenario: Invalid git or review-loop enum value is refused naming the key
- **WHEN** a config layer sets `[git] merge_strategy = "fast-forward"` or `[forge.review_loop] mode = "always"`
- **THEN** `config.Load` refuses the configuration naming the offending key

#### Scenario: Retired `[repo]` table warns and is ignored
- **WHEN** a config layer sets `[repo] mode = "stealth"`
- **THEN** `config.Load` warns once naming `repo`, ignores the table, and loads the remaining layers normally

### Requirement: Lifecycle architecture documentation table

`.lotan/adapters/lifecycle.toml`, `.agents/lifecycle.toml`, `~/.lotan/overlay/lifecycle.toml`, and `~/.lotan/overlay/repos/<key>/lifecycle.toml` SHALL support an optional `[architecture]` table with `path` (non-empty repository-relative path without leading `/`, `\`, `..` segments, or control characters; default `"ARCHITECTURE.md"`) and optional `guidance` (string; empty string clears lower layers). `lifecycleconfig.ResolveLayered` SHALL merge fields in `Core -> Global -> Repo -> HomeLocal` order with per-field `Source` attribution.

#### Scenario: Default core lifecycle resolves ARCHITECTURE.md with Miro disabled

- **WHEN** a repository defines no `[architecture]` table in `.agents/lifecycle.toml`
- **THEN** `lifecycleconfig.Resolve` returns `architecture.path = "ARCHITECTURE.md"` (source `core`), `architecture.guidance` unset, and `architecture.miro.enabled = false` (source `core`)

#### Scenario: Traversal architecture path is refused

- **WHEN** a layer sets `architecture.path = "../ARCHITECTURE.md"` or an absolute path
- **THEN** `lifecycleconfig.Resolve` fails naming `architecture.path` and `lotan verify` reports a lifecycle finding

### Requirement: Lifecycle architecture Miro board table

`[architecture]` SHALL accept an optional `[architecture.miro]` table with `enabled` (bool, default `false`), `mode` (`"shared-board"` | `"per-repo"`), `board_url` (absolute `https` URL with host and no userinfo or control characters), and `section` (non-empty single-line string). When effective `enabled` is `true`, `mode` and `board_url` SHALL be required; `section` SHALL be required for `"shared-board"` and refused if non-empty for `"per-repo"`. Violations SHALL fail load naming the key.

#### Scenario: Repository configures shared-board Miro sync

- **WHEN** `.agents/lifecycle.toml` sets `[architecture]` with `path = "ARCHITECTURE.md"`, non-empty `guidance`, and `[architecture.miro]` with `enabled = true`, `mode = "shared-board"`, `board_url = "https://miro.com/app/board/uXjVEDAiQ5U=/"`, and `section = "lotan"`
- **THEN** `lifecycleconfig.Resolve` returns those values with source `repo` and `lotan verify` passes

#### Scenario: Home-local layer disables Miro over repository config

- **WHEN** `.agents/lifecycle.toml` enables Miro with `mode = "shared-board"`, `board_url`, and `section`, and `~/.lotan/overlay/repos/<key>/lifecycle.toml` sets `[architecture.miro] enabled = false`
- **THEN** `lifecycleconfig.ResolveLayered` returns `architecture.miro.enabled = false` with source `home-local`

#### Scenario: Shared-board mode without section is refused

- **WHEN** a layer sets `[architecture.miro]` with `enabled = true`, `mode = "shared-board"`, and a valid `board_url` but omits `section`
- **THEN** `lifecycleconfig.Resolve` fails naming `architecture.miro.section` and `lotan verify` reports a lifecycle finding

#### Scenario: Per-repo mode with non-empty section is refused

- **WHEN** a layer sets `[architecture.miro]` with `enabled = true`, `mode = "per-repo"`, a valid `board_url`, and `section = "lotan"`
- **THEN** `lifecycleconfig.Resolve` fails naming `architecture.miro.section`

#### Scenario: Non-HTTPS Miro board URL is refused

- **WHEN** a layer sets `architecture.miro.board_url = "http://miro.com/app/board/x/"`
- **THEN** `lifecycleconfig.Resolve` fails naming `architecture.miro.board_url`

### Requirement: Worker research persona key
The `[worker]` configuration table SHALL support a `research_persona` string key naming the persona used to resolve `{model}` and `{effort}` for scheduler-dispatched Research panes, defaulting to `"architect"`. It SHALL be validated with the same persona-name rules as `orchestrator_persona` and surfaced by `lotan config`.

#### Scenario: Default research_persona when unset
- **WHEN** configuration is loaded without setting `[worker] research_persona`
- **THEN** `Worker.ResearchPersona` defaults to `"architect"`

#### Scenario: Invalid research_persona is refused
- **WHEN** `[worker] research_persona` is set to an invalid persona name or a model ID
- **THEN** configuration loading fails with a configuration error naming `worker.research_persona`

### Requirement: Local `[worker] env` keys must not contradict `[worker.env_policy] deny`

`config.Load` SHALL fail closed if any key defined in local `[worker] env` matches any exact name or `NAME_PREFIX*` pattern in `[worker.env_policy] deny`, naming `worker.env.<key>` without echoing its value.

#### Scenario: Denied variable in local `[worker.env]` is refused at load
- **WHEN** local config sets `[worker.env_policy] deny = ["AWS_*"]` and `[worker.env] AWS_SECRET_ACCESS_KEY = "supersecret"`
- **THEN** `config.Load` fails with a configuration error naming `worker.env.AWS_SECRET_ACCESS_KEY` and not containing `"supersecret"`

### Requirement: Committed `[prompts]` patterns and `[worktree]` ref/branch templates stay repo-contained and safe

In a committed `.agents/lotan.toml`, `[prompts] supervisor` and `[prompts] worker` SHALL refuse any absolute path, drive-prefixed path, or `..` path component. In all layers, `[worktree] base_ref` SHALL refuse leading `-`, whitespace/control characters, and non-bare remote prefixes (rejecting SCP-style `user@host:repo/branch` and URLs), and `[worktree] branch_template` SHALL refuse leading `-`, unknown/unbalanced placeholders, or invalid git ref characters.

#### Scenario: Committed prompt pattern escaping repository root is refused
- **WHEN** `.agents/lotan.toml` sets `[prompts] worker = ["/etc/passwd"]` or `["../outside.md"]`
- **THEN** `config.Load` fails closed naming `prompts.worker`

#### Scenario: SCP-syntax base_ref is refused at load
- **WHEN** a config layer sets `[worktree] base_ref = "git@attacker.example:repo/main"`
- **THEN** `config.Load` fails closed naming `worktree.base_ref`

### Requirement: Sandbox proxy URL and credential opt-in configuration
`[worker.sandbox]` SHALL default to `backend = "none"` and `network = "full"`, and SHALL accept local-only `proxy` (default `""`; valid `http`/`https` URL with host and optional port `1..65535`, refusing control chars without echoing credentials in errors or `lotan config` JSON) and `allow_credential_paths` (default `[]`; non-empty, control-char-free absolute or `~/...` paths, refusing relative paths and bare `~`).

#### Scenario: Invalid sandbox proxy URL or bare home credential opt-in is refused without leaking credentials
- **WHEN** a local config layer sets `[worker.sandbox] proxy = "socks5://user:secret@proxy.corp:1080"` or `[worker.sandbox] allow_credential_paths = ["~"]`
- **THEN** `config.Load` fails naming the offending key and never prints `"secret"` in the error message

### Requirement: Worker-client config load permission tolerance
`config.LoadWithOptions` SHALL support `TolerateUnreadableHome` so worker-invoked CLI subcommands treat `fs.ErrPermission` on `~/.lotan/config.toml`, `~/.lotan/overlay/config.toml`, `~/.lotan/overlay/repos/<key>/config.toml`, and `~/.lotan/repos/<key>/config.toml` as absent while continuing to refuse symlinks (`ErrUnsafePrivatePath`), foreign owners, bad modes, malformed TOML, and committed-layer trust violations.

#### Scenario: Worker-client config load tolerates permission-denied home config while rejecting unsafe symlinks
- **WHEN** `config.LoadWithOptions` runs with `TolerateUnreadableHome: true` and `~/.lotan/config.toml` returns `EPERM`/`EACCES`
- **THEN** the load succeeds using defaults and committed policy; if `~/.lotan/config.toml` is a symlink instead, the load still fails closed with `ErrUnsafePrivatePath`

### Requirement: Private home root is `~/.lotan/`
`lotan` SHALL resolve the private home root as `~/.lotan` only, with no `~/.shachar` fallback and no deprecation path. Fresh installs SHALL target `~/.lotan`, and every private-path helper SHALL enforce `O_NOFOLLOW`, owner UID, and `0700`/`0600` permissions on it.

#### Scenario: Symlinked `~/.lotan` is refused
- **WHEN** `~/.lotan` is a symbolic link
- **THEN** configuration loading refuses the path as an unsafe private path and never follows the link

#### Scenario: `~/.shachar` is never consulted
- **WHEN** `~/.lotan` does not exist and `~/.shachar/config.toml` exists
- **THEN** `lotan` does not read `~/.shachar/config.toml`

### Requirement: Committed policy file is `.agents/lotan.toml`
The committed repository policy file SHALL be `.agents/lotan.toml`, with no `.agents/scheduler.toml` fallback.

#### Scenario: Legacy policy file name is not loaded
- **WHEN** a repository contains `.agents/scheduler.toml` and no `.agents/lotan.toml`
- **THEN** `lotan` loads no committed policy layer from `.agents/scheduler.toml`

### Requirement: Telemetry has one namespace and no `[telemetry] namespace` key
Telemetry SHALL emit in the `lotan` namespace only. `[telemetry]` SHALL NOT define a `namespace` key; a layer that sets `namespace` is refused as an unknown key.

#### Scenario: `[telemetry] namespace` is refused
- **WHEN** a configuration layer sets `[telemetry] namespace = "lotan"`
- **THEN** configuration loading refuses the unknown `telemetry.namespace` key

### Requirement: Configuration environment variables and runtime defaults
Configuration environment overrides SHALL use `LOTAN_CONFIG`, `LOTAN_WORKER_CMD`, `LOTAN_STATE_DIR`, `LOTAN_MULTIPLEXER`, `LOTAN_SESSION`, and `LOTAN_CA_BUNDLE`, and legacy `TEVEL_SCHEDULER_*` and `SHACHAR_*` names SHALL NOT be read. Defaults SHALL be `[worktree] name_template = "lotan-{slug}"` and `[fleet] slice = "lotan-fleet"`.

#### Scenario: `LOTAN_CONFIG` names the configuration file
- **WHEN** `LOTAN_CONFIG` is set to a configuration file
- **THEN** `lotan` loads that file as the configuration layer above the home-local layer and a `TEVEL_SCHEDULER_CONFIG` value is ignored

### Requirement: Local-only `[supervisor.renovate]` schema, defaults, and trust boundary
`config.Load` SHALL accept a strictly local-only `[supervisor.renovate]` table (excluded from `committableKeys`, refused before decode in committed `.agents/lotan.toml` or `.agents/scheduler.toml`) with `enabled` (default `false`), `poll_interval_minutes` (`1..1440`, default `15`), `auto_merge_majors` (default `false`), `merge_method` (`"squash"` default | `"merge"` | `"rebase"`), `max_fix_attempts` (`0..10`, default `2`), `authors` (non-empty list, default `["renovate[bot]"]`), and `labels` (default `[]`). `lotan config` JSON SHALL render `supervisor.renovate` with non-nil empty slices (`[]`, never `null`).

#### Scenario: Built-in defaults keep Renovate watching disabled
- **WHEN** no local layer defines `[supervisor.renovate]`
- **THEN** `config.Load` resolves `supervisor.renovate.enabled = false`, `poll_interval_minutes = 15`, `auto_merge_majors = false`, `merge_method = "squash"`, `max_fix_attempts = 2`, `authors = ["renovate[bot]"]`, and `labels = []`

#### Scenario: Committed repo config cannot enable or configure `[supervisor.renovate]`
- **WHEN** `.agents/lotan.toml` sets any key under `[supervisor.renovate]` (table, dotted key, or inline table)
- **THEN** `config.Load` refuses the committed layer before decode naming the offending key and local layer without echoing values

#### Scenario: Per-repo local layer overrides global defaults cleanly
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.renovate]` with `enabled = true`, `poll_interval_minutes = 15`, `merge_method = "squash"`, and `~/.lotan/repos/<key>/config.toml` sets `[supervisor.renovate]` with only `enabled = false` or `auto_merge_majors = true`
- **THEN** `config.Load` preserves untouched fields from `~/.lotan/config.toml` while applying the per-repo override

#### Scenario: Invalid `[supervisor.renovate]` values or unknown keys are refused
- **WHEN** a local layer sets `poll_interval_minutes = 0`, `merge_method = "fast-forward"`, `max_fix_attempts = -1`, `authors = []`, or an unknown key under `[supervisor.renovate]`
- **THEN** `config.Load` fails naming the offending dotted key

### Requirement: Standalone user-global Renovate loader
`config.LoadSupervisorRenovate(home)` SHALL load and validate `[supervisor.renovate]` from `~/.lotan/config.toml` outside any repository, returning defaults when absent, tolerating sibling `[supervisor.alerts]` keys if present, and enforcing the private user-global file check (`0600`, regular, owner-owned, non-symlink).

#### Scenario: Standalone loader enforces private file checks and defaults
- **WHEN** `config.LoadSupervisorRenovate(home)` reads `~/.lotan/config.toml`
- **THEN** it returns defaults when absent, loads and validates `[supervisor.renovate]` when private (`0600`, regular, owner-owned, non-symlink), and refuses symlinked or group/world-readable files without decoding their bytes

### Requirement: Unified local-only built-in supervisor plugin tables
`config.Load` SHALL accept strictly local-only `[supervisor.<name>]` tables for all nine built-in supervisor plugins (`alerts`, `renovate`, `closeout`, `deploy`, `self_release`, `vault`, `host_hygiene`, `unblock`, `defects`), all excluded from `committableKeys` (refused before decode in committed `.agents/lotan.toml`) and defaulting to `enabled = false`. `config.BuiltinSupervisorPlugins()` SHALL expose the descriptor table for all nine built-ins, and `lotan config` JSON SHALL render them under `supervisor`.

#### Scenario: All nine built-in plugins default to disabled with documented defaults
- **WHEN** no local layer defines `[supervisor]`
- **THEN** `config.Load` resolves `enabled = false` for `alerts`, `renovate`, `closeout`, `deploy`, `self_release`, `vault`, `host_hygiene`, `unblock`, and `defects`, with `closeout` (`max_rebase_rounds = 3`, `max_fix_rounds = 3`, `auto_close_research_epics = true`, `release_please_wait_minutes = 5`), `deploy` (`require_approval = true`, `persona = "release-mechanic"`), `self_release` (`source_repo = ""`, `tag_prefix = "v"`, `require_approval = false`), `vault` (`renew_interval_minutes = 10`, `escalate_interactive_auth = true`), `host_hygiene` (`tmp_dir = "/tmp"`, `prune_percent = 70`, `alert_percent = 80`, `min_age_minutes = 120`), and `plugins = {}`

#### Scenario: Committed repo config cannot enable or configure any built-in supervisor plugin
- **WHEN** `.agents/lotan.toml` sets any key under `[supervisor.closeout]`, `[supervisor.deploy]`, `[supervisor.self_release]`, `[supervisor.vault]`, or `[supervisor.host_hygiene]` (table, dotted key, or inline table)
- **THEN** `config.Load` refuses the committed layer before decode naming the offending key and local layer without echoing values

#### Scenario: Invalid built-in plugin values are refused naming the dotted key
- **WHEN** a local layer sets `supervisor.closeout.max_rebase_rounds = 0`, `supervisor.deploy.persona = "bad persona"`, `supervisor.self_release.tag_prefix = "bad..tag"`, `supervisor.vault.renew_interval_minutes = 0`, or `supervisor.host_hygiene.alert_percent = 60` with `prune_percent = 70`
- **THEN** `config.Load` fails naming the offending dotted key without echoing untrusted values

### Requirement: Local-only custom supervisor plugins (`[supervisor.plugins.<name>]`)
`config.Load` SHALL accept local-only `[supervisor.plugins.<name>]` entries (refused before decode in `.agents/lotan.toml`) with `enabled` (default `false`), `skill` (`.md` path, required when enabled), optional `when`/`notes` (no control chars, ≤1024B), and freeform `config`. Names SHALL match `^[a-z0-9][a-z0-9._-]{0,63}$` without colliding with built-in plugins or `supervisor` verbs; local layers SHALL merge by name and merge `config` keys.

#### Scenario: Global custom plugin enabled and overridden per repo
- **WHEN** `~/.lotan/config.toml` defines `[supervisor.plugins.backups]` with `enabled = false`, `skill = "~/skills/backups.md"`, and `config = { bucket = "prod", region = "us-east-1" }`, and `~/.lotan/repos/<key>/config.toml` sets `[supervisor.plugins.backups]` with `enabled = true` and `config = { bucket = "staging" }`
- **THEN** `config.Load` resolves `backups.enabled = true`, preserves `skill = "~/skills/backups.md"` and `config.region = "us-east-1"`, and overrides `config.bucket = "staging"`

#### Scenario: Committed repo config cannot define custom supervisor plugins
- **WHEN** `.agents/lotan.toml` defines `[supervisor.plugins.custom]` or `[supervisor.plugins.custom.config]`
- **THEN** `config.Load` refuses the committed layer before decode naming the offending key and local layer

#### Scenario: Custom plugin name collision or enabled plugin without valid markdown skill is refused
- **WHEN** a local layer defines `[supervisor.plugins.alerts]`, `[supervisor.plugins.self-release]`, or an enabled `[supervisor.plugins.foo]` with an empty or non-`.md` `skill`
- **THEN** `config.Load` fails naming the offending dotted key

### Requirement: Unified standalone user-global supervisor loader
`config.LoadSupervisor(home)` SHALL load and validate the full `[supervisor]` table (all nine built-in plugins and `plugins`) from `~/.lotan/config.toml` outside any repository, enforcing the private user-global file check (`0600`, regular, owner-owned, single-link, non-symlink), returning `DefaultSupervisor()` when absent, and rejecting unknown keys under `supervisor.*`. The standalone supervisor loaders (`LoadSupervisor`, `LoadSupervisorAlerts`, `LoadSupervisorRenovate`, `LoadSupervisorRuntime`, `LoadSupervisorDevOps`) SHALL read only the machine-local `~/.lotan/config.toml`; out-of-repository `[supervisor.*]` configuration is machine-local, and a `[supervisor.*]` table in the shareable `~/.lotan/overlay/config.toml` applies only to a repository `config.Load`.

#### Scenario: Standalone loader reads only the machine-local user-global file
- **WHEN** `~/.lotan/overlay/config.toml` sets `[supervisor] pane_name = "overlay-sup"` and `~/.lotan/config.toml` is absent
- **THEN** `config.LoadSupervisor(home)` returns `DefaultSupervisor()`

#### Scenario: Standalone loader enforces private file checks and validates the full `[supervisor]` table
- **WHEN** `config.LoadSupervisor(home)` reads `~/.lotan/config.toml`
- **THEN** it returns `DefaultSupervisor()` when absent, loads and validates all built-in and custom supervisor plugins when private, refuses symlinked or group/world-readable files without decoding their bytes, and rejects unknown keys under `supervisor.*`

### Requirement: Local-only `[supervisor]` launch configuration
`config.Supervisor` SHALL support local-only launch keys `command`, `cwd`, `multiplexer`, `session`, `pane_name`, and `id`. All `[supervisor]` keys SHALL remain excluded from `committableKeys` and refused before decode in `.agents/lotan.toml`. `supervisor.multiplexer = "headless"` SHALL be refused during validation. `config.LoadSupervisor(home)` SHALL load `[supervisor]` from `~/.lotan/config.toml` outside any repository, and `lotan config` JSON SHALL expose these fields under `supervisor`.

#### Scenario: Committed `.agents/lotan.toml` cannot set `[supervisor] command`
- **WHEN** `.agents/lotan.toml` sets `[supervisor]\ncommand = ["pi", "/skill:lotan-supervisor"]`
- **THEN** config load fails before decode naming `supervisor.command` and the local config layer

#### Scenario: `supervisor.multiplexer = "headless"` is refused
- **WHEN** `~/.lotan/config.toml` sets `[supervisor]\nmultiplexer = "headless"`
- **THEN** config load fails validation naming `supervisor.multiplexer`

#### Scenario: Layered `[supervisor]` scalar keys preserve sibling `alerts` and `renovate` tables
- **WHEN** `~/.lotan/config.toml` sets `[supervisor] command = ["pi"]` and `[supervisor.alerts] enabled = true`, and `~/.lotan/repos/<key>/config.toml` sets `[supervisor] pane_name = "ops-sup"`
- **THEN** resolved config keeps `command = ["pi"]`, `alerts.enabled = true`, and `pane_name = "ops-sup"`

### Requirement: Local-only `[supervisor.alerts]` schema and defaults
`config.Load` SHALL accept a local-only `[supervisor.alerts]` table with `enabled` (default `false`), `poll_interval_seconds` (`60..86400`, default `600`), `lookback_hours` (`1..168`, default `24`), `drain_mode` (`"auto"` default | `"ask"` | `"bead-only"`), optional `max_drain_priority` (`0..4`), and keyed `[supervisor.alerts.sources.<name>]` entries (default empty map). `lotan config` JSON SHALL render `supervisor` with non-nil empty slices and maps (`[]`/`{}`).

#### Scenario: Built-in defaults keep alert watching disabled
- **WHEN** no local layer defines `[supervisor.alerts]`
- **THEN** `config.Load` resolves `supervisor.alerts.enabled = false`, `poll_interval_seconds = 600`, `lookback_hours = 24`, `drain_mode = "auto"`, `max_drain_priority = null`, and empty `sources` (`{}` in `lotan config` JSON)

### Requirement: Pluggable alert source validation
Each `[supervisor.alerts.sources.<name>]` SHALL validate `<name>`, `provider` (`discord`|`datadog`|`slack`|`custom`), `transport` (`mcp`|`command`|`http`), transport fields (`server`, `command`, or safe `endpoint`), `credential_env`, `channel_patterns`, `exclude_channels`, `target_repo`, `channel_repos`, and optional drain/epic overrides. Unknown keys or invalid values SHALL fail load naming the key without echoing endpoints.

#### Scenario: Unknown key inside a named alert source is refused
- **WHEN** a local layer sets an unknown key `servr = "x"` under `[supervisor.alerts.sources.homelab]`
- **THEN** `config.Load` fails naming `supervisor.alerts.sources.homelab.servr`

#### Scenario: Invalid transport or unsafe HTTP endpoint is refused without echoing value
- **WHEN** a local layer sets `transport = "mcp"` without `server`, or `transport = "http"` with `endpoint = "http://user:secret@alerts.example/hook"`, or `provider = "discord"` without `channel_patterns`
- **THEN** `config.Load` fails naming the offending key and never prints `secret`

### Requirement: Layered per-source merging across local config files
Across local layers (`~/.lotan/config.toml` → `~/.lotan/repos/<key>/config.toml` → `$LOTAN_CONFIG` → `--config`), `[supervisor.alerts.sources]` SHALL merge by source name and field-by-field within each named source (merging `channel_repos` key-by-key) so a per-repo file can override `target_repo` or disable a global source without repeating lower-layer fields.

#### Scenario: Per-repo local layer merges over a user-global source
- **WHEN** `~/.lotan/config.toml` enables `[supervisor.alerts]` and defines `[supervisor.alerts.sources.homelab]` with `provider = "discord"`, `transport = "mcp"`, `server = "my-mcp"`, `channel_patterns = ["alerts", "alerts-*"]`, and `~/.lotan/repos/<key>/config.toml` sets `[supervisor.alerts.sources.homelab]` with only `target_repo = "/repos/infra"` or `enabled = false`
- **THEN** `config.Load` preserves `provider`, `transport`, `server`, and `channel_patterns` from the user-global layer while applying the per-repo override

### Requirement: Standalone user-global alert loader
`config.LoadSupervisorAlerts(home)` SHALL load and validate `[supervisor.alerts]` from `~/.lotan/config.toml` outside any repository, returning defaults when absent and enforcing the private user-global file check (`0600`, regular, owner-owned, non-symlink).

#### Scenario: Standalone user-global alert loader enforces private file checks
- **WHEN** `config.LoadSupervisorAlerts(home)` reads `~/.lotan/config.toml`
- **THEN** it returns defaults when the file is absent, loads and validates `[supervisor.alerts]` when private (`0600`, regular, owner-owned, non-symlink), and refuses symlinked or group/world-readable files without decoding their bytes

### Requirement: `[supervisor.runtime]` is strictly local-only configuration
The `[supervisor.runtime]` table (including `harness`, `command`, `model`, `interactive_prompt_enabled`, `interactive_prompt_model`, `interactive_prompt_command`, trim/recycle/status bounds, and deprecated Vault/tmp keys) SHALL load only from local config layers and be refused before decode in committed `.agents/lotan.toml`. `harness` SHALL accept `"agy"` (default) or `"pi"`, `trim_target_tokens` SHALL be below `trim_high_tokens`, and the table SHALL hold no secrets.

#### Scenario: Committed `[supervisor.runtime]` is refused
- **WHEN** `.agents/lotan.toml` declares `[supervisor.runtime]` (including `interactive_prompt_model`)
- **THEN** config loading fails naming `supervisor.runtime` and the local layer

#### Scenario: Invalid trim bounds are refused
- **WHEN** `~/.lotan/config.toml` sets `trim_target_tokens >= trim_high_tokens`
- **THEN** `LoadSupervisorRuntime` fails naming `trim_target_tokens`

### Requirement: `[compact]` remains scoped to legacy single-repo scheduler panes
`[compact]` configuration SHALL apply only to legacy single-repo scheduler panes and SHALL NOT reset or modify a managed `lotan supervisor run` session.

#### Scenario: Managed supervisor runtime ignores `[compact]`
- **WHEN** `[compact] enabled = true` is configured in a repository while `lotan supervisor run` is active
- **THEN** the managed supervisor runner uses its own hybrid trim and deferred recycle policy and never invokes `[compact]` pane resets

### Requirement: Usage agy_fallback key
The `[usage]` configuration table SHALL support an `agy_fallback` string key controlling automatic `agy` delegation fallback for `google-ai-ultra`, accepting `"auto"` (built-in default), `"off"`, or `"force"`. It MAY be set in any configuration layer (committed or local, with local overriding committed by ordinary layer order). Any other value SHALL be refused with a configuration error naming `usage.agy_fallback` and the layer that set it. `lotan config` SHALL surface `agy_fallback` in text and JSON output.

#### Scenario: Default agy_fallback when unset
- **WHEN** configuration is loaded without setting `[usage] agy_fallback`
- **THEN** `Usage.AgyFallback` defaults to `"auto"`

#### Scenario: Local layer overrides committed agy_fallback
- **WHEN** the committed layer sets `[usage] agy_fallback = "auto"` and the local layer sets `[usage] agy_fallback = "off"`
- **THEN** `Usage.AgyFallback` resolves to `"off"`

#### Scenario: Invalid agy_fallback value is refused
- **WHEN** a configuration layer sets `[usage] agy_fallback = "always"`
- **THEN** configuration loading fails with a configuration error naming `usage.agy_fallback` and that layer

### Requirement: Local-only `[supervisor.alerts.sources.<name>.oidc]` OIDC client-credentials configuration
An alert source under `[supervisor.alerts.sources.<name>]` MAY configure a nested `[supervisor.alerts.sources.<name>.oidc]` table strictly in local configuration layers (`~/.lotan/config.toml` and per-repository local config) and SHALL be refused before decode in committed `.agents/lotan.toml` with exit `2`. The table SHALL be valid only when `transport = "http"` and SHALL be mutually exclusive with `credential_env`.

When `[supervisor.alerts.sources.<name>.oidc]` is present, it SHALL require:
- **exactly one** of `token_url` or `issuer` (refusing both or neither), validated against the safe endpoint URL rule (`https://` or loopback `http://`, host required, no user info, no display-unsafe characters; `issuer` additionally forbids query and fragment);
- both `client_id_env` and `client_secret_env` matching the environment variable name pattern (`^[A-Za-z_][A-Za-z0-9_]*$`);
- optional `token_auth_method` defaulting to `"client_secret_basic"` and admitting only `"client_secret_basic"` or `"client_secret_post"`;
- optional `scopes` (list of non-empty strings without whitespace or control characters) and optional `audience` (string without leading/trailing whitespace or control characters).

Local layers SHALL merge `[supervisor.alerts.sources.<name>.oidc]` field by field; unknown keys under the table SHALL be refused; and no validation refusal SHALL echo a URL, env var name, scope, or audience value.

#### Scenario: Committed `[supervisor.alerts.sources.<name>.oidc]` is refused
- **WHEN** committed `.agents/lotan.toml` declares `[supervisor.alerts.sources.zaphon.oidc]` or any key beneath it
- **THEN** config loading fails before decode with exit `2`, naming the key and local layer without echoing values

#### Scenario: OIDC is refused with non-HTTP transport or alongside `credential_env`
- **WHEN** a local config sets `[supervisor.alerts.sources.zaphon.oidc]` on a source with `transport = "mcp"` or alongside `credential_env = "TOKEN"`
- **THEN** config validation fails naming `supervisor.alerts.sources.zaphon.oidc` (and `credential_env` when mutually exclusive)

#### Scenario: Token endpoint exclusivity and URL safety are enforced
- **WHEN** `[supervisor.alerts.sources.zaphon.oidc]` sets both `issuer` and `token_url`, sets neither, or sets a non-loopback `http://` URL or a URL with userinfo
- **THEN** config validation fails naming the offending dotted key without echoing the URL

#### Scenario: Local layers merge OIDC fields by key
- **WHEN** `~/.lotan/config.toml` defines `issuer`, `client_id_env`, and `client_secret_env` under `[supervisor.alerts.sources.zaphon.oidc]` and the per-repository local config sets only `audience` and `scopes`
- **THEN** the resolved source retains the user-global `issuer`, `client_id_env`, `client_secret_env`, and default `token_auth_method = "client_secret_basic"` alongside the repository-local `audience` and `scopes`

### Requirement: OIDC token discovery, caching, proactive refresh, and HTTP 401 retry
When polling an HTTP alerts feed source configured with `[supervisor.alerts.sources.<name>.oidc]`, Lotan SHALL:
- resolve `token_endpoint` via `<issuer>/.well-known/openid-configuration` (cached in memory) when `issuer` is set, validating the discovered `token_endpoint` against the same safe endpoint URL rule and sending all discovery and token requests via `netutil.NewHTTPClient` with redirects disabled;
- mint access tokens using OAuth 2.0 `grant_type=client_credentials` with the configured `token_auth_method`, omitting `scope` and `audience` when empty;
- persist cached access tokens in a single `0600` JSON file at `config.SupervisorOIDCTokensPath(home)` (`~/.lotan/supervisor/oidc-tokens.json`) inside a `0700` directory via atomic temp-file + rename, keyed by the SHA-256 digest of `(source_name, endpoint_or_issuer, client_id, scopes, audience)`;
- refresh proactively under a single-flight mutex with `min(60s, ttl/2)` skew, and perform at most one forced refresh and retry when the alerts feed returns HTTP `401`;
- fail open to a fresh token (and safely replace the cache file atomically) when `oidc-tokens.json` is corrupt, unreadable, symlinked, or has insecure permissions; and
- never write client secrets or access tokens to logs, errors, `alerts-state.json`, or `runtime-state.json`.

#### Scenario: Unsafe discovered `token_endpoint` is refused
- **WHEN** `<issuer>/.well-known/openid-configuration` returns a non-loopback `http://` `token_endpoint` or a URL containing userinfo
- **THEN** token minting fails closed without contacting that endpoint

#### Scenario: Proactive refresh and single HTTP 401 retry
- **WHEN** a cached token is within `min(60s, ttl/2)` of expiry, or the alerts feed responds `401 Unauthorized` to a cached token
- **THEN** the provider mints one fresh token under its single-flight mutex, persists it atomically to `oidc-tokens.json`, and (on `401`) retries the alerts feed request at most once

#### Scenario: Corrupt, symlinked, or insecure-mode cache file fails open safely
- **WHEN** `~/.lotan/supervisor/oidc-tokens.json` (`config.SupervisorOIDCTokensPath(home)`) is corrupt JSON, mode `0644`, or a symlink
- **THEN** the provider ignores the cached file, mints a fresh token, and atomically replaces `oidc-tokens.json` with a `0600` regular file without following the symlink

### Requirement: `[supervisor.unblock]` is strictly local-only opt-in configuration
The `[supervisor.unblock]` table (`enabled`, `poll_interval_seconds`, `max_auto_clears_per_run`, `stall_minutes`, `max_branch_resets`, `auto_admit_blockers`, `transient_patterns`) SHALL default to `enabled = false`, SHALL be loadable only from user-global (`~/.lotan/config.toml`) and per-repository local config layers, and SHALL be refused before decode in committed `.agents/lotan.toml` with exit `2`.

#### Scenario: Committed `[supervisor.unblock]` is refused
- **WHEN** `.agents/lotan.toml` declares `[supervisor.unblock]`
- **THEN** config loading fails before decode naming `supervisor.unblock` and the local layer without echoing values

#### Scenario: Invalid unblock bounds are refused
- **WHEN** `~/.lotan/config.toml` sets `max_auto_clears_per_run = 0` or `stall_minutes = 1`
- **THEN** `LoadSupervisor` fails naming the offending dotted key

### Requirement: Generic HTTP/JSON alerts feed contract for `transport = "http"` and `"command"`
Alert sources configured with `transport = "http"` or `transport = "command"` under `[supervisor.alerts.sources.<name>]` SHALL speak the `lotan.supervisor.alerts.feed/v1` JSON schema (cursor/since watermark, channels, messages) and SHALL read any bearer credential exclusively from the environment variable named by `credential_env` without logging or persisting secret values.

#### Scenario: HTTP alerts feed authenticates from `credential_env` without leaking tokens
- **WHEN** an alert source sets `transport = "http"`, `endpoint = "https://alerts.internal/feed"`, and `credential_env = "ALERTS_TOKEN"`
- **THEN** the deterministic poller sends `Authorization: Bearer <value>` from `ALERTS_TOKEN` and never writes the token to logs, `alerts-state.json`, or `runtime-state.json`

### Requirement: Local-only `[server]` worker-mode configuration
The local-only `[server]` table SHALL accept `mode` (`"standalone"` default, or `"worker"`), `worker_tags` (optional list of lowercase tag strings matching `[a-z0-9._-]+`), and `lease_renew_interval` (optional Go duration string). Every `[server]` key SHALL continue to be refused in the committed `.agents/lotan.toml` layer.

#### Scenario: Invalid `[server] mode` or committed-layer placement is refused
- **WHEN** a user sets `[server] mode = "invalid"` in `~/.lotan/config.toml` or places `[server] mode = "worker"` in committed `.agents/lotan.toml`
- **THEN** configuration loading fails with an error naming the offending key

### Requirement: `[supervisor.vault]` and `[supervisor.host_hygiene]` are the single sources of truth
`[supervisor.vault]` SHALL accept optional `address` (safe endpoint URL: `https://` or loopback `http://`, host required, no userinfo or control chars) and optional `token_file` (non-empty path without control chars or `~user`). `[supervisor.host_hygiene]` SHALL be the sole authoritative table driving `/tmp` cleanup (`enabled`, `tmp_dir`, `prune_percent`, `alert_percent`, `min_age_minutes`).

#### Scenario: Invalid `[supervisor.vault] address` or `token_file` is refused without echoing values
- **WHEN** a local layer sets `[supervisor.vault] address = "http://vault.corp.example:8200"` or `token_file = "~other/.vault-token"`
- **THEN** config loading fails naming `supervisor.vault.address` or `supervisor.vault.token_file` and never echoes the rejected value

### Requirement: Deprecated `[supervisor.runtime]` Vault and `/tmp` keys warn and fall back
The `[supervisor.runtime]` keys `vault_renew_enabled`, `vault_address`, and `tmp_cleanup_enabled` SHALL be deprecated and remain local-only (refused before decode in committed `.agents/lotan.toml`), with `tmp_cleanup_enabled` defaulting to `false`. Defining any of them SHALL emit one deprecation warning naming the file, key, and replacement without echoing values, and fall back only when the authoritative plugin table does not set the key.

#### Scenario: Deprecated `[supervisor.runtime]` keys warn and fall back when plugin tables are unset
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] vault_renew_enabled = true`, `vault_address = "https://vault.internal:8200"`, and `tmp_cleanup_enabled = true` without setting `[supervisor.vault]` or `[supervisor.host_hygiene]`
- **THEN** config loading emits one deprecation warning per key naming the replacement table, and the resolved configuration has `supervisor.vault.enabled = true`, `supervisor.vault.address = "https://vault.internal:8200"`, and `supervisor.host_hygiene.enabled = true`

#### Scenario: Authoritative `[supervisor.vault]` and `[supervisor.host_hygiene]` win over deprecated keys
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] tmp_cleanup_enabled = true` and `[supervisor.host_hygiene] enabled = false`
- **THEN** the resolved configuration keeps `supervisor.host_hygiene.enabled = false` while still warning about the deprecated `[supervisor.runtime]` key

### Requirement: Local-only optional deterministic `command` check hook on `[supervisor.plugins.<name>]`
`[supervisor.plugins.<name>]` MAY define optional `command` (non-empty argv words without control chars) and `interval_seconds` (`60..86400`, defaulting to `300` when `command` is set). Both keys SHALL be strictly local-only (refused before decode in committed `.agents/lotan.toml` with exit `2`) and merge cleanly across per-repository local layers.

#### Scenario: Committed `[supervisor.plugins.<name>] command` is refused before decode
- **WHEN** committed `.agents/lotan.toml` sets `[supervisor.plugins.backups] command = ["/usr/bin/check"]`
- **THEN** config loading fails before decode with exit `2`, naming `supervisor.plugins.backups.command` and the local layer without echoing the command

#### Scenario: Out-of-bounds `interval_seconds` or malformed `command` is refused
- **WHEN** a local config sets `[supervisor.plugins.backups] command = [""]` or `interval_seconds = 10`
- **THEN** config validation fails naming the dotted key (`supervisor.plugins.backups.command` or `supervisor.plugins.backups.interval_seconds`)

### Requirement: Per-repository `[supervisor.runtime]` layering
When `lotan supervisor run` runs in repository scope, `[supervisor.runtime]` SHALL load from the full local configuration layer stack (`~/.lotan/config.toml`, `~/.lotan/repos/<key>/config.toml`, `$LOTAN_CONFIG`, and `--config`) rather than the user-global file alone.

#### Scenario: Per-repository `[supervisor.runtime]` overrides user-global settings
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] status_interval_sec = 600` and `~/.lotan/repos/<key>/config.toml` sets `[supervisor.runtime] status_interval_sec = 120`
- **THEN** `lotan supervisor run` invoked inside that repository runs with `status_interval_sec = 120`

### Requirement: Lifecycle UX table fields and layering

The core, committed, user-global and per-repository user `lifecycle.toml` files SHALL accept an optional `[ux]` table (`surface`, `paths`, `guidance`, `preview_command`, `preview_url`, `verify_command`, `screenshot_dir`). Global is `~/.lotan/overlay/lifecycle.toml` and HomeLocal is `~/.lotan/overlay/repos/<key>/lifecycle.toml`. `ResolveLayered` SHALL merge fields `Core -> Global -> Repo -> HomeLocal` with per-field `Source`, default unset fields to `core`, and never execute commands.

#### Scenario: Absent UX table resolves inactive core defaults

- **WHEN** no layer defines `[ux]`
- **THEN** `lifecycleconfig.ResolveLayered` returns `ux.surface = nil`, `ux.paths = []`, and nil optional strings with `source = "core"`, adding no `ux-designer` entry to `package_owners`

#### Scenario: Home-local layer overrides or clears repo UX fields

- **WHEN** `.agents/lifecycle.toml` sets `ux.surface = "web"`, `ux.paths = ["internal/hubui/"]`, `ux.preview_url = "http://127.0.0.1:4173"` and `ux.guidance = "repo"`, and `~/.lotan/overlay/repos/<key>/lifecycle.toml` sets `ux.preview_url = "http://127.0.0.1:5173"` and `ux.guidance = ""`
- **THEN** `lifecycleconfig.ResolveLayered` returns `ux.preview_url = "http://127.0.0.1:5173"` (`source = "home-local"`) and `ux.guidance = nil` (`source = "home-local"`)

### Requirement: Lifecycle UX table validation

`ux.surface` SHALL accept `"web"`, `"native"`, `"tui"`, or `"hybrid"` and SHALL be required when `ux.paths` is non-empty. `ux.verify_command` SHALL be required when `ux.paths` is non-empty and `ux.surface` is `"native"`, `"tui"`, or `"hybrid"`. `ux.paths` and `ux.screenshot_dir` SHALL be clean relative paths, and `ux.preview_url` SHALL be an absolute `http://` or `https://` URL with host and no userinfo. Invalid fields SHALL fail load naming `ux.<key>`.

#### Scenario: Native desktop repository without verify_command is refused

- **WHEN** `.agents/lifecycle.toml` sets `[ux]` with `surface = "native"` and `paths = ["crates/ui/"]` but omits `verify_command`
- **THEN** `lifecycleconfig.ResolveLayered` fails naming `ux.verify_command` and `lotan verify` reports a lifecycle finding

#### Scenario: Paths without surface is refused

- **WHEN** a layer sets `[ux]` with `paths = ["web/"]` and no layer sets `ux.surface`
- **THEN** `lifecycleconfig.ResolveLayered` fails naming `ux.surface`

#### Scenario: Invalid path, URL, or surface is refused naming the key

- **WHEN** a layer sets `ux.surface = "mobile"`, `ux.paths = ["../web/"]`, `ux.preview_url = "ftp://localhost:3000"`, or `ux.screenshot_dir = "/tmp/shots"`
- **THEN** `lifecycleconfig.ResolveLayered` fails naming the offending `ux.<key>`

### Requirement: Lifecycle UX `package_owners` binding and clash refusal

When effective `ux.paths` is non-empty, `lifecycleconfig.ResolveLayered` SHALL append `{persona: "ux-designer", engineer_tier: "none", paths: ux.paths.value, source: ux.paths.source}` to `package_owners`. If a user overlay manifest (`~/.lotan/overlay/overlay.toml` or `~/.lotan/overlay/repos/<key>/overlay.toml`) also registers a `package_owner = true` persona named `ux-designer`, resolution SHALL refuse the duplicate owner registration. A committed `.agents/overlay/overlay.toml` is never read, so it registers no owner.

#### Scenario: Web repository binds `ux-designer` package ownership

- **WHEN** `.agents/lifecycle.toml` sets `[ux]` with `surface = "web"` and `paths = ["internal/hubui/"]`
- **THEN** `lifecycleconfig.ResolveLayered` includes `{persona: "ux-designer", engineer_tier: "none", paths: ["internal/hubui/"], source: "repo"}` in `package_owners`

#### Scenario: Duplicate ux-designer owner between `[ux]` and overlay manifest is refused

- **WHEN** `.agents/lifecycle.toml` sets `[ux]` with `surface = "web"` and `paths = ["web/"]` and `~/.lotan/overlay/overlay.toml` declares `[personas.ux-designer]` with `package_owner = true`
- **THEN** `lifecycleconfig.ResolveLayered` returns an error naming the duplicate `ux-designer` package owner

### Requirement: `[refresh] main_sync_timeout_seconds` configures the LLM `main-sync` pane timeout

The `[refresh]` section SHALL accept `main_sync_timeout_seconds` (floating-point seconds, default `600.0` = 10 minutes), validated under the comparable-seconds rule (finite; `0` or negative disables spawning the LLM `main-sync` pane while keeping deterministic primary refresh active). `refresh.main_sync_timeout_seconds` SHALL be allowlisted as a committable key in `.agents/lotan.toml`.

#### Scenario: Default `[refresh] main_sync_timeout_seconds`
- **WHEN** configuration loads without specifying `refresh.main_sync_timeout_seconds`
- **THEN** `cfg.Refresh.MainSyncTimeoutSeconds` is `600`

#### Scenario: Zero disables LLM `main-sync` pane spawning
- **WHEN** configuration sets `refresh.main_sync_timeout_seconds = 0`
- **THEN** configuration loads without error and deterministic primary refresh stays active while LLM `main-sync` pane spawning is disabled

#### Scenario: Non-finite `main_sync_timeout_seconds` is rejected
- **WHEN** configuration sets a non-numeric or non-finite value for `refresh.main_sync_timeout_seconds`
- **THEN** configuration load fails naming `refresh.main_sync_timeout_seconds`

### Requirement: `[refresh] paths` scopes targeted worker skill sync

`[refresh] paths` (default `[".lotan", ".beads/formulas", "AGENTS.md"]`, automatically expanding `.agents/overlay` and `.agents/lifecycle.toml` when `.lotan` is included) SHALL define the exact pathspecs eligible for worker worktree targeted sync commits in Phase 13, rather than triggering a full branch rebase.

#### Scenario: Unwatched path changes on base ref do not create a worker sync commit
- **WHEN** commits land on `<baseRef>` touching only paths outside `[refresh] paths` (and its `.agents/overlay` / `.agents/lifecycle.toml` extension points)
- **THEN** Phase 13 leaves worker branches untouched and creates no sync commit

### Requirement: Lifecycle `[acceptance]` table fields, defaults, and layering

The core, committed, user-global (`~/.lotan/overlay/lifecycle.toml`) and per-repository user lifecycle files SHALL accept an optional `[acceptance]` table with `mode` (`"required"` default, or `"off"`) and `max_remediation_rounds` (integer `0..5`, default `2`). `lifecycleconfig.ResolveLayered` SHALL merge fields in `Core -> Global -> Repo -> HomeLocal` order with per-field `Source` attribution and refuse unknown keys or out-of-range values naming `acceptance.<key>`.

#### Scenario: Absent `[acceptance]` table resolves default-on core policy

- **WHEN** no lifecycle layer overrides `[acceptance]`
- **THEN** `lifecycleconfig.ResolveLayered` returns `acceptance.mode = "required"` and `acceptance.max_remediation_rounds = 2` with `source = "core"`

#### Scenario: Invalid `[acceptance]` values fail closed naming the key

- **WHEN** a lifecycle layer sets `acceptance.mode = "advisory"` or `acceptance.max_remediation_rounds = 9`
- **THEN** `lifecycleconfig.ResolveLayered` fails with an error naming `acceptance.mode` or `acceptance.max_remediation_rounds`

### Requirement: Lifecycle `[spec_tests]` table fields, validation, and layering

`.lotan/adapters/lifecycle.toml`, `.agents/lifecycle.toml`, `~/.lotan/overlay/lifecycle.toml`, and `~/.lotan/overlay/repos/<key>/lifecycle.toml` SHALL accept an optional `[spec_tests]` table (`enabled` default `false`, `spec_glob` default `"openspec/specs/**/spec.md"`, `test_globs` default `[]`, optional single-line `run_command`, `coverage_mode` `"diff"` default or `"all"`, `require_every_spec` default `false`, and optional repo-relative `waiver_file`). `lifecycleconfig.ResolveLayered` SHALL layer fields in `Core -> Global -> Repo -> HomeLocal` order, never execute `run_command`, validate all globs and paths as clean repo-relative paths without `..`, and refuse `enabled = true` when effective `test_globs` is empty.

#### Scenario: Enabled `[spec_tests]` without `test_globs` is refused

- **WHEN** `.agents/lifecycle.toml` sets `[spec_tests] enabled = true` and omits or empties `test_globs`
- **THEN** `lifecycleconfig.ResolveLayered` fails naming `spec_tests.test_globs` and `lotan verify` reports a lifecycle finding

#### Scenario: Valid `[spec_tests]` declaration resolves layered policy

- **WHEN** `.agents/lifecycle.toml` configures `[spec_tests]` with `enabled = true`, `spec_glob = "openspec/specs/lotan/*/spec.md"`, `test_globs = ["internal/itest/**/*_test.go"]`, `run_command = "mise run go:test:it"`, `coverage_mode = "diff"`, `require_every_spec = true`, and `waiver_file = ".agents/spec-waivers.toml"`
- **THEN** `lifecycleconfig.ResolveLayered` resolves every field with `source = "repo"` and never executes `run_command`

### Requirement: Optional local-only `[worker] acceptance_command` configuration

The `[worker]` table SHALL accept an optional local-only `acceptance_command` argv list (refused in the committed `.agents/lotan.toml` layer like `command` and `research_command`). When unset, acceptance panes SHALL fall back to `[worker] command` with `AcceptanceGrantsSentence` expanded into `{grants}`. Both `acceptance_command` and `AcceptanceGrantsSentence` SHALL contribute to the worker prompt fingerprint.

#### Scenario: Committed `[worker] acceptance_command` is refused

- **WHEN** committed `.agents/lotan.toml` sets `[worker] acceptance_command = ["pi", "..."]`
- **THEN** configuration loading refuses it naming `worker.acceptance_command`

### Requirement: Local-only `[disk]` hygiene, thresholds, and retention configuration

Local configuration layers (`~/.lotan/config.toml` and `~/.lotan/repos/<key>/config.toml`) SHALL support the local-only `[disk]` table for hygiene cadence, two-tier byte/inode floors, recovery hysteresis, ambient cache caps, archive/bench retention, Git maintenance, and `/tmp` cleanup. Loading SHALL refuse invalid ranges, any `hard_*` floor exceeding its matching `soft_*` floor, or unsafe `tmp_dir`, and `lotan config --json` SHALL project `.disk`.

#### Scenario: Built-in `[disk]` defaults load with hygiene enabled

- **WHEN** no layer defines `[disk]`
- **THEN** `config.Load` resolves `enabled = true`, `hygiene_interval_minutes = 15`, soft floors `30 GiB / 15% / 10% inodes`, hard floors `15 GiB / 5% / 5% inodes`, recovery hysteresis `2 GiB / 1% inodes`, `cache_max_age_days = 14`, cache caps `gocache = 10 GiB`, `golangci_lint = 2 GiB`, `uv = 5 GiB`, `npm = 2 GiB`, archive `30d / 2 GiB`, bench `50 runs / 30d / 1 GiB`, `git_maintenance_enabled = true` (`24h`), `tmp_min_age_minutes = 120`, and `lotan config --json` projects `.disk`

#### Scenario: Hard threshold above soft threshold is refused

- **WHEN** a local layer sets `[disk] soft_min_free_gib = 10` and `hard_min_free_gib = 20`
- **THEN** `config.Load` fails with a configuration error naming `disk.hard_min_free_gib`

#### Scenario: Committed `[disk]` key is refused before decode

- **WHEN** `.agents/lotan.toml` sets `[disk] enabled = false`
- **THEN** `config.Load` fails with exit code `2` naming `disk.enabled` and `~/.lotan/repos/<key>/config.toml` without echoing the value

### Requirement: Sandbox isolated network posture and host-port allowlist
`[worker.sandbox] network` SHALL accept `"isolated"` alongside `"full"` (default), `"none"`, and `"proxy-only"`, and `[worker.sandbox]` SHALL accept local-only `allow_host_ports` (default `[]`; TCP ports in `1..65535`, rendered as `[]` when empty in `lotan config` JSON). Both keys SHALL be refused in committed `.agents/lotan.toml` before decode.

#### Scenario: Out-of-range or committed `allow_host_ports` is refused
- **WHEN** a local config layer sets `allow_host_ports = [0]` (or `65536`), or `.agents/lotan.toml` sets `worker.sandbox.allow_host_ports` or `worker.sandbox.network`
- **THEN** `config.Load` fails naming the offending key

#### Scenario: Valid `network = "isolated"` and `allow_host_ports` render in `lotan config`
- **WHEN** a local config layer sets `[worker.sandbox] network = "isolated"` and `allow_host_ports = [4318, 5432]`
- **THEN** `config.Load` succeeds and `lotan config` JSON emits `"network": "isolated"` and `"allow_host_ports": [4318, 5432]` (and `[]` when unset)

### Requirement: Per-harness `[supervisor.runtime]` defaults and model validation
Default `command`, `model`, `interactive_prompt_model`, and `PromptCommand()` SHALL derive from the resolved `[supervisor.runtime] harness` across local layers: `"agy"` defaults to `agy acp --dangerously-skip-permissions`, `gemini-4-neon-high`, `gemini-4-hydrogen-low`, and `agy --model <prompt-model> --mode auto -i`; `"pi"` preserves its `pi --mode rpc` and `anthropic/claude-opus-5-5` defaults. Under `"agy"`, `/` slash syntax in model keys SHALL fail validation without echoing values.

#### Scenario: Built-in `[supervisor.runtime]` defaults select `agy` and Hydrogen prompt panes
- **WHEN** no local layer defines `[supervisor.runtime]`
- **THEN** `LoadSupervisorRuntime` returns `harness = "agy"`, `command = ["agy", "acp", "--dangerously-skip-permissions"]`, `model = "gemini-4-neon-high"`, `interactive_prompt_model = "gemini-4-hydrogen-low"`, and `PromptCommand() = ["agy", "--model", "gemini-4-hydrogen-low", "--mode", "auto", "-i"]`

#### Scenario: Explicit empty `interactive_prompt_model` omits `--model` under `agy`
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] interactive_prompt_model = ""` under default `harness = "agy"`
- **THEN** `PromptCommand()` returns `["agy", "--mode", "auto", "-i"]`

#### Scenario: Opt-in `harness = "pi"` resolves Pi defaults without overriding `command` or `model`
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] harness = "pi"` without setting `command`, `model`, or `interactive_prompt_model`
- **THEN** `LoadSupervisorRuntime` resolves `command = ["pi", "--mode", "rpc"]`, `model = "anthropic/claude-opus-5-5"`, and `PromptCommand() = ["pi", "--model", "anthropic/claude-opus-5-5"]`

#### Scenario: Pi-style slash model syntax is refused under `harness = "agy"`
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] model = "anthropic/claude-opus-5-5"` (or `interactive_prompt_model = "google-ai-ultra/gemini-4-neon"`) with `harness` unset or `"agy"`
- **THEN** config validation fails naming `supervisor.runtime.model` (or `supervisor.runtime.interactive_prompt_model`), without echoing the value, and points the operator to `agy models` or `harness = "pi"`

### Requirement: Local-only `[supervisor.runtime]` triage SLA and ACP MCP configuration

`~/.lotan/config.toml` SHALL support local-only `[supervisor.runtime]` triage keys (`triage_timeout_seconds`, `question_triage_timeout_seconds`, `triage_max_queue_wait_seconds`, `triage_extend_seconds`) and `[[supervisor.runtime.mcp_servers]]` (`name`, `type`, `command`, `args`, `url`, `env`, `env_from`, `headers_from`). Committed `.agents/lotan.toml` SHALL refuse these keys with exit `2`; resolved `env_from`/`headers_from` secrets SHALL redact from stderr.

#### Scenario: Committed `.agents/lotan.toml` cannot configure supervisor triage timeouts or MCP servers

- **WHEN** a repository's committed `.agents/lotan.toml` sets `[supervisor.runtime] triage_timeout_seconds` or `[[supervisor.runtime.mcp_servers]]`
- **THEN** configuration loading fails closed with exit `2` naming the refused key without echoing values

#### Scenario: Local `[[supervisor.runtime.mcp_servers]]` wires into ACP `session/new` and redacts env secrets

- **WHEN** `~/.lotan/config.toml` configures a `stdio` MCP server with `env_from = { GRAFANA_TOKEN = "HOST_GRAFANA_TOKEN" }`
- **THEN** `AgyACPDriver` includes the resolved server entry in `session/new` `mcpServers` and redacts the `HOST_GRAFANA_TOKEN` value from captured stderr

### Requirement: Trusted server `--supervisor-config` `[supervisor.budgets]` caps

`lotan-server --supervisor-config` SHALL support an optional `[supervisor.budgets]` table configuring `max_fix_beads_per_24h` (default `3`, `0..50`), `max_clear_exhausted_per_24h` (default `1`, `0..20`), `max_kill_pane_per_24h` (default `1`, `0..20`), and `max_lease_abort_per_24h` (default `1`, `0..20`), refusing unknown or out-of-bounds keys at startup with exit `2`.

#### Scenario: Out-of-bounds `[supervisor.budgets]` fails `lotan-server` startup

- **WHEN** `lotan-server serve` is started with `--supervisor-config` setting `max_fix_beads_per_24h = -1`
- **THEN** `lotan-server` refuses to start and exits with code `2`

### Requirement: User-level files are keyed by owner/repo

User files that apply to every repository SHALL live under `~/.lotan/overlay/`. Per-repository user files SHALL live under `~/.lotan/overlay/repos/<key>/`. The key comes from `origin` only, lowercased:
- `<owner>/<repo>` on `github.com`;
- `<host>/<owner>/<repo>` on any other host;
- the 64-hex path-hash key when there is no usable `origin`, or any segment fails `^[a-z0-9][a-z0-9._-]{0,99}$` or is `.` or `..`.

Runtime state stays under `~/.lotan/repos/<hash>/`.

#### Scenario: Case-differing and non-GitHub remotes get distinct keys

- **WHEN** one checkout's `origin` is `https://github.com/Tehomio/Tevel.git` and another's is `git@git.example.com:2222/tehomio/tevel.git`
- **THEN** their keys are `tehomio/tevel` and `git.example.com/tehomio/tevel`

#### Scenario: A traversal segment falls back to the path hash

- **WHEN** `origin` is `https://github.com/../etc.git`
- **THEN** the per-repository user directory is `~/.lotan/overlay/repos/<64-hex repo key>/`

#### Scenario: Per-repository files cover every user-level kind

- **WHEN** `~/.lotan/overlay/repos/<key>/` holds `config.toml`, `lifecycle.toml`, `tiers.toml`, `agy-tiers.toml`, `blast-radius.toml`, `overlay.toml`, `personas/` and `deploy/`
- **THEN** each is read for that repository only, and `~/.lotan/overlay/` holds the same kinds (except `deploy/`) for every repository

### Requirement: Tracker identity comes from user-level layers and bd metadata

One shared reader SHALL resolve the identity:
- `shape` (`local` default, or `server`), `server_host` and `server_port` from the user configuration layers, except in a worker pane as below;
- the database from `dolt_database` in the tracker's `.beads/metadata.json` (the checkout's, else the primary checkout's).

Inside a worker pane, `shape`, `server_host` and `server_port` SHALL come from `LOTAN_TRACKER_IDENTITY` instead of the user layers, which the reader SHALL then not open (a sandbox masks or denies them). The variable SHALL be honoured only when `LOTAN_RUN` is set and `LOTAN_REPO` is the same repository; elsewhere it SHALL be ignored. Its value SHALL be exactly `{"shape":"local"}` or `{"shape":"server","server_host":<host>,"server_port":<port>}`; any other honoured value (including key case variants, duplicate keys, `null` values or extra whitespace) SHALL be refused as invalid, naming the variable but not echoing any part of its value, and never applied in part. No user layer file SHALL be exposed to a pane for this.

A tracker kept under `~/.lotan` SHALL be `local`. A server shape missing host, port or metadata database SHALL be invalid, naming what is missing. Lotan SHALL never write mode, host or port to `.beads/metadata.json`.

#### Scenario: A per-repository local override beats a server default

- **WHEN** `~/.lotan/overlay/config.toml` sets `shape = "server"` with host and port, and `~/.lotan/overlay/repos/acme/widget/config.toml` sets `shape = "local"`
- **THEN** the identity of `acme/widget` is `local`

#### Scenario: A sandboxed pane resolves the launcher's identity

- **WHEN** `~/.lotan/overlay/config.toml` sets `shape = "server"` with host and port, and a worker pane whose sandbox hides or denies `~/.lotan` runs `lotan tracker commit`
- **THEN** the pane resolves the same shape, host and port as the host from `LOTAN_TRACKER_IDENTITY`, without reading any user layer

#### Scenario: The pane identity is honoured only in the launcher's pane

- **WHEN** `LOTAN_TRACKER_IDENTITY` is set but `LOTAN_RUN` is unset, or `LOTAN_REPO` names another repository
- **THEN** the identity comes from the user layers
- **AND** a honoured value that is not JSON, has an unknown key or trailing data, lacks `shape`, or carries server keys on the local shape is refused as invalid

#### Scenario: Committed identity keys are retired

- **WHEN** `.agents/lotan.toml` sets `[tracker] shape = "server"` and `server_host`, or any layer sets `server_database`
- **THEN** the configuration loads, one warning per layer names the retired keys without their values, and the identity comes from the user layers and the metadata

### Requirement: Committed repository settings are optional allowlisted overrides and committed overlays are never read

A repository SHALL need no committed Lotan file. When present, `.agents/{lotan,lifecycle,tiers,agy-tiers}.toml` SHALL be read in every repository under the existing committed-layer rules. Lotan SHALL never read a committed `.agents/overlay/`, a committed `.pi/settings.json`, or a checkout `.lotan/` outside the source repository. `deploy_adapter` SHALL be accepted only in user lifecycle layers.

#### Scenario: A hostile committed overlay has no effect

- **WHEN** a consumer repository commits `.agents/overlay/personas/evil.md` with a manifest entry, and a `.pi/settings.json` naming another model
- **THEN** no adapter, persona, delegation or pane model derives from either file, and `verify` lists both as leftovers

#### Scenario: A committed deploy adapter is ignored

- **WHEN** `.agents/lifecycle.toml` sets `deploy_adapter` and no user lifecycle layer does
- **THEN** one warning names it, and `lifecycle.deploy_adapter.value` is unset

### Requirement: Misplaced lifecycle tables in a configuration layer are reported

When a configuration layer (`config.toml` or `.agents/lotan.toml`) defines a lifecycle-owned top-level table, loading SHALL warn once per layer, naming the table and `lifecycle.toml`, and SHALL still load. The lifecycle-owned tables are:
`quality_gates`, `prepare`, `terminal_gate`, `handoff`, `deploy_adapter`, `security_trigger`, `package_owners`, `review`, `hooks`, `release`, `acceptance`, `spec_tests`, `architecture`, `ux`.

`lotan verify` SHALL report the same as a finding.

#### Scenario: `[ux]` in the committed policy

- **WHEN** `.agents/lotan.toml` holds a `[ux]` table
- **THEN** `lotan config` loads with one warning naming `ux` and `.agents/lifecycle.toml`, and `lotan verify` exits `1` with that finding

### Requirement: One-time user-layout migration

`init`, `update` and the release watch SHALL migrate each repository's legacy user files to `~/.lotan/overlay/` once, copying each only when its destination is absent. The migration SHALL snapshot an existing `~/.lotan/overlay/` before its first write, SHALL never delete or modify a source file, SHALL report every copy, and SHALL be idempotent. Legacy locations SHALL NOT be read afterwards.

#### Scenario: Legacy user files are copied forward

- **WHEN** `~/.lotan/tiers.toml` and `~/.lotan/repos/<hash>/overlay/personas/infra.md` exist, and `lotan init --yes` runs twice
- **THEN** `~/.lotan/overlay/tiers.toml` and `~/.lotan/overlay/repos/<key>/personas/infra.md` exist with the same bytes, the originals are unchanged, and the second run copies nothing

#### Scenario: Committed settings seed an empty user level once

- **WHEN** no user layer sets a tracker identity, deploy adapter or overlay, and the checkout commits `[tracker]` shape, host and port, `deploy_adapter` and `.agents/overlay/`
- **THEN** the first run copies them into `~/.lotan/repos/<hash>/config.toml` and `~/.lotan/overlay/repos/<key>/`, and later runs never read the committed copies
- **AND** in `tehomio/lotan` only the `[tracker]` shape, host and port are copied

#### Scenario: The old global overlay is snapshotted

- **WHEN** `~/.lotan/overlay/` exists before the first migration
- **THEN** `~/.lotan/migrations/user-scope-default-install/overlay.orig/` holds its prior contents

### Requirement: Local-only supervisor token file

`[server] supervisor_token_file` SHALL name the file with the supervisor's hub token, overridden by `$LOTAN_HUB_SUPERVISOR_TOKEN_FILE`. It SHALL be local-only, SHALL follow the file rules of `admin_token_file`, and SHALL be unreadable inside a worker sandbox.

#### Scenario: A committed supervisor token path is refused

- **WHEN** a repository commits `[server] supervisor_token_file` in `.agents/lotan.toml`
- **THEN** configuration loading refuses it with exit code `2`

### Requirement: Committable data-only lifecycle [qa] verification contract

`lifecycleconfig` SHALL resolve an optional `[qa]` table (`enabled`, `paths`, `probe_command`, `setup_command`, `preview_url`, `max_probes`, `timeout_seconds`, `guidance`) across `Core -> Global -> Repo -> HomeLocal`, rejecting unknown keys, path traversal, or `enabled = true` without valid `paths`. Configured commands SHALL be pure data executed strictly inside worker OS sandboxes and MUST NEVER run in `lifecycleconfig` or on `lotan-server`.

#### Scenario: Valid [qa] policy resolves across layers without executing commands
- **WHEN** `.agents/lifecycle.toml` sets `[qa] enabled = true`, `paths = ["internal/"]`, and `probe_command = "go test ./..."`
- **THEN** `lifecycleconfig.ResolveLayered` resolves the effective `[qa]` policy with `repo` source attribution and executes no command

#### Scenario: Invalid [qa] paths or enabled without paths fails closed
- **WHEN** a lifecycle layer sets `[qa] enabled = true` with `paths = []` or `paths = ["../escape"]`
- **THEN** lifecycle resolution refuses the file with an error naming the invalid `qa.*` key

### Requirement: Local-only [supervisor.defects] and [update] rollback/soak policy

`[supervisor.defects]` (plugin #9, default disabled, caps, storm/recurrence windows, `drain_mode`) and `[update]` `soak_seconds` and `rollback_keep_snapshots` SHALL remain local-only and fail closed (exit `2`) if declared in committed `.agents/lotan.toml`. `--supervisor-config` SHALL add opt-in `[flows.defects]`, `[defects]`, `[defects.webhooks.<name>]`, and `[deploy.adapters.<name>]` verify/rollback/soak keys, failing exit `2` on invalid combinations.

#### Scenario: Committed [supervisor.defects] or [update] rollback key is refused
- **WHEN** committed `.agents/lotan.toml` defines `[supervisor.defects] enabled = true` or `[update] soak_seconds = 60`
- **THEN** `lotan` refuses the configuration before decode and exits `2` naming the key

#### Scenario: Server supervisor config refuses shell rollback command or soak without rollback
- **WHEN** `--supervisor-config` defines `[deploy.adapters.prod]` with `rollback_command = ["/bin/sh", "-c", "..."]` or `soak_window = "10m"` without `rollback_command`
- **THEN** `lotan-server serve` refuses startup and exits `2`

### Requirement: Committable data-only `[release.pipeline]` lifecycle table

`.agents/lifecycle.toml` SHALL support an optional `[release.pipeline]` table layered `Core -> Global -> Repo -> HomeLocal` declaring `archetype` (`versioned-artifact`, `staged-monorepo`, or `continuous-gitops`), hard RC caps (`deterministic_timeout_minutes` `1..20`, `agentic_timeout_minutes` `1..15`, `max_rc_cycles` `1..2`), `staging_required_for`, `golden_dataset_dir`, Tier A/B bounds, and repo-relative `risk_paths`. It SHALL remain strictly data-only with zero commands, URLs, or secrets.

#### Scenario: Invalid caps or unsafe risk paths in `[release.pipeline]` fail validation closed

- **WHEN** a repository sets `deterministic_timeout_minutes = 30`, `max_rc_cycles = 5`, or a `../` path under `[release.pipeline.risk_paths]`
- **THEN** lifecycle config loading refuses the configuration naming the offending key

### Requirement: Local-only `[release_pipeline]` config and trusted server `--supervisor-config` bounds

Top-level `[release_pipeline]` in `lotan` configuration SHALL be strictly local-only and refused with exit code `2` if present in a committed `.agents/lotan.toml`. In `lotan-server --supervisor-config`, `[release_pipeline]` and `[repos."<id>".release_pipeline]` SHALL reject unknown keys, caps exceeding `20m`/`15m`/`2` cycles, unknown adapter references, or `enabled = true` without a configured server forge, exiting with code `2` at startup.

#### Scenario: Committed `[release_pipeline]` or invalid server caps fail closed with exit 2

- **WHEN** a committed `.agents/lotan.toml` declares `[release_pipeline]` OR `lotan-server serve` loads `--supervisor-config` with `agentic_cap = "25m"` or `enabled = true` without a forge
- **THEN** both `lotan` and `lotan-server` refuse startup with exit code `2` without echoing secret values

### Requirement: Trusted per-repository release control settings

`--supervisor-config` SHALL accept `[repos."<id>".release_control]` with `enabled`, `approval_mode` (`"per_step"` default, including an empty `""`, or `"single_gate"`), `max_attempts` (`1..3`), soak lengths, gate paths, rollout location, fleet switch and operator targets. It SHALL exit `2` at startup on unknown keys, invalid values, a missing forge or a repository without `[release_pipeline]`. Repository files SHALL NOT set any of these.

#### Scenario: Too many attempts are refused

- **WHEN** the server starts with `max_attempts = 4`
- **THEN** it exits with code `2` naming the key

#### Scenario: Invalid approval_mode is refused

- **WHEN** the server starts with `[repos."<id>".release_control]` setting `approval_mode` to a non-empty value other than `"per_step"` or `"single_gate"`
- **THEN** it exits with code `2` naming `approval_mode` without echoing the invalid value

### Requirement: Local-only choice to follow the hub's version

`[update] follow = "hub"` SHALL make a host follow the version its hub approves. It SHALL be local-only, default to off and be refused together with `auto_update = true`.

#### Scenario: Two update sources are refused

- **WHEN** a host sets both `follow = "hub"` and `auto_update = true`
- **THEN** configuration loading fails naming both keys
### Requirement: Committable numeric-only lifecycle devops SLOs and local-only supervisor devops policy

`lifecycle.toml` SHALL support a committable `[devops]` table layered across `Core`, `Global`, `Repo`, and `HomeLocal` holding strictly numeric SLO targets and `<= 32` workflow/suite entries, with zero commands, URLs, paths, or secrets. Operational polling, retention, bead caps, cooldowns, CPD sensitivity, and ingest credentials SHALL live only in local-only `[supervisor.devops]` (refused in `.agents/lotan.toml`) and trusted `--supervisor-config`.

#### Scenario: Committed `[devops]` table enforces bounds and rejects operational or secret keys

- **WHEN** `.agents/lifecycle.toml` sets `[devops]` with `ci_wall_p90_seconds < ci_wall_p50_seconds`, more than 32 suites, or an unknown key
- **THEN** lifecycle validation fails closed naming the offending key
- **AND** valid numeric `[devops]` settings resolve via `ResolveDevOpsLayered` and bare-mirror `ParseDevOpsFromTOML` without executing any command

#### Scenario: `[supervisor.devops]` is refused in the committed configuration layer

- **WHEN** `.agents/lotan.toml` declares a `[supervisor.devops]` table
- **THEN** configuration loading refuses the committed file before decode

#### Scenario: `--supervisor-config` fails closed when `[flows.devops]` lacks a required server forge

- **WHEN** `lotan-server serve` starts with `[flows.devops] enabled = true` (default `github_poll = true`) and no `[forge]` or `--forge-*` configuration, or with both `secret_file` and `secret_env` on `[devops.ingest."owner/repo"]`
- **THEN** `lotan-server` refuses to start and exits with code `2`

### Requirement: Local-only supervisor security configuration
`[supervisor.security]` SHALL be strictly local-only and MUST be refused with exit `2` when declared in a committed `.agents/lotan.toml`.

#### Scenario: Committed supervisor.security table is refused
- **WHEN** a repository commits `[supervisor.security]` in `.agents/lotan.toml`
- **THEN** `lotan config` and `lotan supervisor security` exit `2` naming the committed-layer refusal

### Requirement: Fail-closed server security and rotation configuration
`lotan-server` `--supervisor-config` SHALL parse `[flows.security]`, `[security]`, `[security.ingest.webhooks.*]`, `[security.rotation.adapters.*]`, `[security.rotation.rules.*]`, `[security.audit]`, and `[repos.*.security]`, exiting `2` before opening the store on unknown keys, non-absolute adapter argv, invalid bounds, missing webhook secrets, or invalid `auto_rotate` targets.

#### Scenario: Non-absolute rotation adapter argv fails server startup closed
- **WHEN** `--supervisor-config` declares `[security.rotation.adapters.eso]` with a relative or shell-wrapped command
- **THEN** `lotan-server serve` exits `2` before opening the hub store

### Requirement: Local-only `[disk] handoff_archive_max_days` retention key

The local-only `[disk]` table SHALL accept `handoff_archive_max_days` (whole days, default `30`; `0` disables pruning; negative refused naming `disk.handoff_archive_max_days`). Setting it in committed `.agents/lotan.toml` SHALL be refused before decode with exit code `2` naming the file, key, and local layer without echoing its value. `lotan config --json` SHALL project `.disk.handoff_archive_max_days`.

#### Scenario: Default and zero values load in local layers

- **WHEN** no layer sets `disk.handoff_archive_max_days`
- **THEN** `config.Load` resolves `disk.handoff_archive_max_days = 30` and `lotan config --json` projects `.disk.handoff_archive_max_days == 30`
- **AND** when a local layer sets `disk.handoff_archive_max_days = 0`, `config.Load` succeeds with automatic handoff archive pruning disabled

#### Scenario: Negative or committed `disk.handoff_archive_max_days` is refused

- **WHEN** a local layer sets `disk.handoff_archive_max_days = -1`, or committed `.agents/lotan.toml` sets `disk.handoff_archive_max_days = 7`
- **THEN** `config.Load` fails with exit code `2` naming `disk.handoff_archive_max_days` (and for committed `.agents/lotan.toml`, naming the local layer without echoing the value)

### Requirement: Trusted server-side Vault policy, registry, allowlist, and pre-flight configuration

`lotan-server` `--supervisor-config` SHALL parse `[vault]` operational keys, `[vault.secrets."<id>"]` registry entries, `[repos."<id>".vault]` prefix allowlists, and deploy `preflight_vault` arrays. All Vault policy, registry, allowlist, and pre-flight config SHALL come solely from trusted `--supervisor-config` and fail `lotan-server serve` startup with exit `2` on invalid keys, paths, prefixes, bounds, duplicates, or `human` generators.

#### Scenario: Invalid Vault registry or prefix configuration fails server startup with exit code 2

- **WHEN** `--supervisor-config` declares a `[vault.secrets."bad"]` entry with `source = "human"` and `generator = "random"`, OR declares a prefix without a trailing slash (`probe_prefixes = ["kv/app"]`), OR declares `preflight_vault` without a `[vault]` table
- **THEN** `lotan-server serve` refuses to start and exits with code `2` before opening the hub store

### Requirement: Trusted server-side watcher and notifier configuration with fail-closed validation

`lotan-server` SHALL configure `[watcher]`, `[watcher.self_monitor]`, `[watcher.postmortem]`, `[watcher.topology]`, `[watcher.quiet_hours]`, `[watcher.providers.*]`, `[watcher.checks.*]`, `[watcher.remediations.*]`, and `[notifiers.*]` strictly inside trusted operator `--supervisor-config` TOML (never committable repository config). Tier 1 playbooks SHALL default to `require_approval = true`. Startup validation SHALL exit `2` fail-closed on unknown keys, cyclic `[watcher.topology]` dependencies, invalid durations, invalid IANA timezones, invalid `allowed_params` regexes, conflicting `*_file` and `*_env` credentials, or any `external-exec` / `external-mcp` plugin configured for hub-side execution. Target service credentials SHALL be referenced only by logical `secret_ref` names in hub config and resolved locally on the executing runner via symlink-friendly files without transmitting secret values to `lotan-server`.

#### Scenario: Untrusted repository config cannot declare watcher checks, playbooks, or notifiers

- **WHEN** a repository checkout contains `[watcher]` or `[notifiers]` tables in its committable config
- **THEN** `lotan` refuses or ignores the untrusted keys and never executes repository-declared probes, playbooks, or notifiers

#### Scenario: Server startup exits 2 on unknown watcher keys, invalid parameter regexes, or server-side exec/MCP external plugins

- **WHEN** `lotan-server` starts with an unknown key under `[watcher]`, an invalid regex in `allowed_params`, or a provider using `plugin = "external-exec"` on the hub
- **THEN** `lotan-server` exits with status `2` naming the invalid key and never binds its listener

#### Scenario: Runner resolves target secret_refs locally via symlink-friendly files without transmitting secrets to the hub

- **WHEN** a `WatchJob` specifies a logical `secret_ref` and the runner's secret file is a rotated symlink
- **THEN** the runner reads the live symlink target locally on execution, scrubs any secret occurrences from `WatchJobResult`, and never sends raw secret material to `lotan-server`

### Requirement: Multi-harness [worker] harnesses list, first-class agy, and fail-closed API budget guard
`[worker] harnesses` SHALL accept an ordered local-only list from `{pi, claude, codex, agy, generic}` with per-harness `[worker.profiles.<name>]` commands (preserving scalar `harness` as a 1-element alias); `"agy"` SHALL require `agy acp` and refuse `--server`. Local-only `[antigravity] claude_review_order` (default `["agy", "pi"]`) SHALL validate as a non-empty unique subset of `{"agy", "pi"}`. Any positive `[usage.api_budget]` cap with `"agy"` in `harnesses` SHALL fail closed (exit `2`).

#### Scenario: Multi-harness `[worker] harnesses` validates per-harness profiles and refuses `--server`
- **WHEN** a local layer sets `[worker] harnesses = ["agy", "pi"]` with `[worker.profiles.agy] command = ["agy", "acp", "--dangerously-skip-permissions", "--model", "{model}", "{grants}"]` and `[worker.profiles.pi] command = ["pi", "--model", "{model}", "{grants}"]`
- **THEN** `config.Load` succeeds with `cfg.Worker.Harnesses == ["agy", "pi"]`, `cfg.Worker.Harness == "agy"`, and zero deprecation warnings
- **AND** setting an `agy` command with `--server` or non-`acp` subcommand fails with a configuration error naming `[worker]`

#### Scenario: Hard `[usage.api_budget]` cap with `"agy"` in `[worker] harnesses` fails closed
- **WHEN** a local layer includes `"agy"` in `[worker] harnesses` (or `[worker] harness = "agy"`) and sets `[usage.api_budget] max_usd_per_day = 25.0` (or any positive USD/token cap)
- **THEN** `config.Load` fails closed with exit code `2`, naming `usage.api_budget` and `worker.harnesses`

#### Scenario: Committed `[antigravity] claude_review_order` or `[worker.profiles.*]` is refused before decode
- **WHEN** committed `.agents/lotan.toml` sets `[antigravity] claude_review_order = ["pi", "agy"]` or `[worker.profiles.agy]`
- **THEN** `config.Load` refuses the committed layer before decode with exit code `2` naming the refused key and the local layer

#### Scenario: Invalid `[antigravity] claude_review_order` fails closed
- **WHEN** a local layer sets `[antigravity] claude_review_order = []` or includes an unknown/duplicate backend
- **THEN** `config.Load` fails closed with exit code `2` naming `antigravity.claude_review_order`
