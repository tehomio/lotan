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

- **WHEN** the repository's committed `.agents/scheduler.toml` is loaded with no other layer
- **THEN** it reports no telemetry destination

#### Scenario: tevel's four-key table loads unchanged

- **WHEN** the local layer holds `otlp_endpoint`, `vault_address`, `vault_secret` and `vault_field` as today
- **THEN** the configuration loads the same values as before this change, with credential source vault

### Requirement: Telemetry source is local-only
Each `[telemetry]` key except `enabled` and `[telemetry.attributes]` is local-only and SHALL be refused in any committed-layer file naming the key and local layer. `enabled` SHALL resolve by layer order EXCEPT that a committed `[telemetry] enabled = true` SHALL NOT override a user-global `[telemetry] enabled = false`; only per-repo home, env, or `--config` layers may re-enable telemetry.

#### Scenario: A committed table is refused
- **WHEN** the committed `.agents/scheduler.toml` sets `telemetry.vault_address` as a table, a dotted key or an inline table, including when the policy file is also named explicitly
- **THEN** the configuration fails to load with an error naming `telemetry.vault_address` and the local layer

#### Scenario: A committed kill switch loads
- **WHEN** the committed `.agents/scheduler.toml` sets `enabled = false` under `[telemetry]`
- **THEN** the configuration loads with telemetry disabled

#### Scenario: A local layer turns telemetry off
- **WHEN** the committed layer sets `enabled = true` under `[telemetry]` and the private per-repository home config sets `enabled = false`
- **THEN** the configuration loads with telemetry disabled, because the home config is later in layer order

#### Scenario: The local layer carries the source
- **WHEN** the private, owner-controlled per-repository home config supplies a complete `[telemetry]` table
- **THEN** the configuration loads and reports that telemetry destination

#### Scenario: An operator-selected file with other names is held to the committed-layer rule
- **WHEN** `TEVEL_SCHEDULER_CONFIG` or `--config` names a file that is not known to have only one name (it has more than one name, or its link count cannot be established) and it sets `telemetry.otlp_endpoint`
- **THEN** the configuration fails to load with an error naming `telemetry.otlp_endpoint` and the local layer, even when the file is not the committed policy

#### Scenario: Committed telemetry kill-switch cannot override user-global opt-out
- **WHEN** `~/.lotan/config.toml` sets `[telemetry] enabled = false` and `.agents/scheduler.toml` sets `[telemetry] enabled = true` with no per-repo local override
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
- **WHEN** `TEVEL_SCHEDULER_CONFIG` or `--config` names a symlink or hardlink to the committed `.agents/scheduler.toml`, and that file sets only `enabled = false` under `[telemetry]`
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

The committed `.agents/scheduler.toml` SHALL document the `[multiplexer]` table in comments only, so that a binary predating this change still loads it.

#### Scenario: Rollback loads the policy

- **WHEN** a binary built before this change loads the committed `.agents/scheduler.toml`
- **THEN** it loads without an unknown-section refusal

### Requirement: Console table

`[web]` SHALL accept:

- `listen`: `host:port` with a numeric port 1–65535, default `"0.0.0.0:7420"`;
- `refresh_seconds`: 1–3600, default 30;
- `closed_window_days`: an integer 1–365, default 7;
- `hosts`: a list of non-empty strings without control characters, default empty.

A value out of range SHALL fail the load, naming the key and not the value. `lotan config` SHALL print the resolved table. The committed repository layer SHALL carry the table only commented out.

#### Scenario: Defaults

- **WHEN** no layer sets `[web]`
- **THEN** `lotan config` prints `listen = 0.0.0.0:7420`, `refresh_seconds = 30`, `closed_window_days = 7` and an empty `hosts`

#### Scenario: Refusal

- **WHEN** a layer sets `refresh_seconds = 0`
- **THEN** the load fails naming `web.refresh_seconds`

### Requirement: Research command key

`[worker]` SHALL accept `research_command`, an argv list, default empty. Like `command`, it is a harness binding set in the local layer and not in the committed one. `lotan config` SHALL print it, and the worker prompt fingerprint SHALL cover it.

#### Scenario: Round trip

- **WHEN** the local layer sets `research_command`
- **THEN** `lotan config` prints it, and changing it changes the worker prompt fingerprint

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
- **WHEN** the committed `.agents/scheduler.toml` sets `team = "platform"` under `[telemetry.attributes]`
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
Lotan SHALL derive private machine-local config and default runtime state under `~/.lotan` from canonical Git common-directory identity, plus a private `0600` user-global file `~/.lotan/config.toml`. Precedence SHALL be built-ins < `~/.lotan/config.toml` < tracked `.agents/scheduler.toml` < per-repo home config < `TEVEL_SCHEDULER_CONFIG` < `--config`. Unsafe or symlinked user-global files SHALL be refused.

#### Scenario: Two worktrees and a separate clone
- **WHEN** linked worktrees and a separate clone of the same remote load configuration
- **THEN** the worktrees share private config and default runtime state, the clone uses its own, and each loads tracked policy from its selected checkout

#### Scenario: Multiple layers supply a value
- **WHEN** a value is set in multiple layers
- **THEN** the precedence is built-ins < `~/.lotan/config.toml` < tracked policy < private per-repo home config < `TEVEL_SCHEDULER_CONFIG` < `--config`, with existing relative-path interpretation preserved

#### Scenario: An explicit state path is set
- **WHEN** an operator sets `state_dir`, `TEVEL_SCHEDULER_STATE_DIR` or `--state-dir`
- **THEN** `--state-dir` wins over the environment override, which wins over effective TOML, which wins over the default; the machine-local config and user-wide usage paths are unchanged

#### Scenario: Path inspection
- **WHEN** the operator requests `lotan config --paths`
- **THEN** it reports resolved paths and pending migration status read-only, without reading the writer selector or printing file contents
- **AND** a pending migration is reported without guessing an effective state directory

#### Scenario: User-global defaults apply across repositories and yield to repo and home-local layers
- **WHEN** `~/.lotan/config.toml` sets `[worker.env_policy] mode = "scrub"` and `[worktree] sweep_grace_days = 14`, and a repository's home-local config sets `sweep_grace_days = 3`
- **THEN** `config.Load` resolves `worker.env_policy.mode = "scrub"` and `worktree.sweep_grace_days = 3`

#### Scenario: Unsafe user-global config file is refused
- **WHEN** `~/.lotan/config.toml` is a symbolic link or is group- or world-readable
- **THEN** `config.Load` fails with a configuration error naming the path and refusal rule without decoding its bytes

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

The `[usage]` table SHALL accept the key `mode` with exactly the values `subscription` and `api`, in the committed layer `.agents/scheduler.toml` and in the local layer, under ordinary layer order (the local layer beats the committed one). A configuration in which no layer sets `mode` SHALL load in subscription billing mode; any other value SHALL fail the load with a configuration error naming `usage.mode`. The rest of `[usage]` SHALL be validated in full in both modes, and `auth_keys` keeps its resolved order. `lotan config` SHALL show the resolved value as `mode` in its `[usage]` table and as `usage.mode` in its JSON form, and SHALL NOT show `enabled`.

#### Scenario: An omitted mode is subscription
- **WHEN** no configuration layer sets `mode` under `[usage]`
- **THEN** the configuration loads in subscription billing mode

#### Scenario: The local layer selects API mode
- **WHEN** the committed layer sets `mode = "subscription"` under `[usage]` and the local layer sets `mode = "api"`
- **THEN** the configuration loads in API billing mode

#### Scenario: An unknown mode is refused
- **WHEN** a layer sets `mode = "metered"` under `[usage]`
- **THEN** the configuration fails to load with an error naming `usage.mode`

#### Scenario: API mode still validates the section
- **WHEN** a layer sets `mode = "api"` and an invalid `poll_seconds` under `[usage]`
- **THEN** the configuration fails to load exactly as it would in subscription billing mode

#### Scenario: The config command shows the mode
- **WHEN** the operator runs `lotan config` with `[usage] mode = "api"`
- **THEN** its `[usage]` table shows `mode` as `api`, its JSON form carries `usage.mode` as `api`, and neither shows `enabled`

### Requirement: Usage enabled key is retired

The `[usage]` key `enabled` SHALL be retired: in any configuration layer and with any value it SHALL be accepted, SHALL produce one warning per layer that sets it, naming `usage.enabled` and pointing at `usage.mode` without printing the value, and SHALL have no effect on the billing mode or on any other setting.

#### Scenario: A committed layer still setting enabled loads
- **WHEN** the committed layer sets `enabled = false` under `[usage]` and no layer sets `mode`
- **THEN** the configuration loads in subscription billing mode with one warning naming `usage.enabled`

#### Scenario: enabled never overrides the mode
- **WHEN** the local layer sets `enabled = true` and `mode = "api"` under `[usage]`
- **THEN** the configuration loads in API billing mode with one warning naming `usage.enabled`

### Requirement: Tracker identity keys

The `[tracker]` table SHALL accept four tracker identity keys: `shape` (`"local"` or `"server"`) and, for the server shape, `server_host` (a non-empty string), `server_port` (an integer from 1 to 65535) and `server_database` (a non-empty string). The identity is ABSENT when `[tracker]` sets none of the four keys, or the table or the committed file is missing. It is PRESENT when `shape = "server"` sets all three `server_*` keys, or when `shape = "local"` sets none of them. Every other combination SHALL fail the load with an error naming the key: a `server_*` key without `shape`, an unknown shape, a missing, empty or out-of-range `server_*` key, or a `server_*` key beside `shape = "local"`. `commit_interval_seconds` is unchanged.
The loader SHALL NOT refuse an ABSENT identity, and the configuration SHALL carry no built-in default identity.

#### Scenario: An absent identity loads

- **WHEN** the committed `.agents/scheduler.toml` sets no `shape`, `server_host`, `server_port` or `server_database` under `[tracker]`
- **THEN** the configuration loads and the identity is absent

#### Scenario: A server identity loads

- **WHEN** the committed layer sets `shape = "server"`, `server_host = "localhost"`, `server_port = 3306` and `server_database = "tevel"` under `[tracker]`
- **THEN** the configuration loads with that server identity

#### Scenario: A local identity loads

- **WHEN** the committed layer sets only `shape = "local"` under `[tracker]`
- **THEN** the configuration loads with the local identity and no server keys

#### Scenario: An incomplete server identity is refused

- **WHEN** the committed layer sets `shape = "server"` without `server_database`
- **THEN** the configuration fails to load with an error naming `tracker.server_database`

#### Scenario: A server key beside the local shape is refused

- **WHEN** the committed layer sets `shape = "local"` and `server_port = 3306`
- **THEN** the configuration fails to load with an error naming `tracker.server_port`

#### Scenario: An out-of-range port is refused

- **WHEN** the committed layer sets `shape = "server"` with `server_port = 65536`
- **THEN** the configuration fails to load with an error naming `tracker.server_port`

### Requirement: The tracker identity is committed or home-local

The tracker identity SHALL be accepted only in the committed layer or, when the committed layer declares none, in the home-local layer.
Any of `tracker.shape`, `tracker.server_host`, `tracker.server_port` or `tracker.server_database` set in the environment-named layer or an explicit `--config` file SHALL fail the load, in any TOML spelling, naming the key and the committed `.agents/scheduler.toml`, unless that layer is positively identified as the committed policy file itself (the same file the loader opened as the committed policy); a file the loader treats as committed only defensively, such as an unrelated multiply linked file, SHALL NOT carry the identity. The home-local layer (`~/.lotan/repos/<repo key>/config.toml`, shared by every worktree of the repository) MAY set the identity; its keys SHALL be judged alone, as one complete identity under the tracker identity grammar, and SHALL never combine with committed keys. When the committed layer declares no identity, the home-local identity SHALL be the identity. When the committed layer declares one, the committed identity SHALL win: a home-local identity naming the same identity SHALL load, and one that contradicts it, or that sits beside an invalid committed identity, SHALL fail the load. Other `[tracker]` keys keep their existing layering.

#### Scenario: A home-local identity supplies a missing committed one

- **WHEN** the committed layer sets no identity key and the home-local layer sets `shape = "local"` under `[tracker]`
- **THEN** the configuration loads with the local-shape identity, in every worktree of the repository

#### Scenario: A contradicting home-local identity is refused

- **WHEN** the committed layer sets a server identity and the home-local layer sets `shape = "local"` under `[tracker]`
- **THEN** the configuration fails to load with an error naming the home-local layer and the committed `.agents/scheduler.toml`

#### Scenario: An explicit file cannot redirect the tracker

- **WHEN** an explicit `--config` file that is not the committed policy sets `server_host` under `[tracker]`
- **THEN** the configuration fails to load with an error naming `tracker.server_host`

#### Scenario: The interval stays layerable

- **WHEN** the local layer sets `commit_interval_seconds` under `[tracker]`
- **THEN** the configuration loads with that interval

#### Scenario: An unrelated multiply linked file cannot carry the identity

- **WHEN** an explicit `--config` file that is not the committed policy but has more than one hard link sets `shape` under `[tracker]`
- **THEN** the configuration fails to load with an error naming `tracker.shape`

### Requirement: The tracker identity is read from the committed file and the home-local layer alone

A consumer of the tracker identity SHALL read it through one shared reader from the repository's committed `.agents/scheduler.toml` and, when that declares no identity, from the repository's home-local layer, without reading any other layer, environment variable or `--config` value. The reader SHALL start no process other than the Git probe that resolves the repository's home layout. It SHALL apply exactly the tracker identity grammar to `[tracker]` and judge no other table. It SHALL report an ABSENT identity as absent without error, SHALL fail when a file cannot be read as TOML or an identity is invalid, and SHALL fail when a home-local identity contradicts the committed one.

#### Scenario: A missing committed file is absent

- **WHEN** the repository has no `.agents/scheduler.toml` and the home-local layer sets no identity key
- **THEN** the reader reports the identity absent, without error

#### Scenario: Other layers do not reach the reader

- **WHEN** the committed file sets a server identity and the environment-named layer exists
- **THEN** the reader returns the committed server identity without reading the environment-named layer

#### Scenario: The home-local identity is read when none is committed

- **WHEN** the committed file sets no identity key and the home-local layer sets a server identity
- **THEN** the reader returns the home-local server identity

#### Scenario: An unrelated table does not fail the reader

- **WHEN** the committed file sets a valid identity and an invalid value in another table
- **THEN** the reader returns the identity without error

#### Scenario: An invalid identity fails the reader

- **WHEN** the committed file sets `server_host` under `[tracker]` without `shape`
- **THEN** the reader fails with an error naming `tracker.server_host`

### Requirement: Worktree sweep keys

`[worktree]` SHALL accept three keys that tune the worktree sweep: `sweep_enabled` (bool, default true), `sweep_grace_days` (whole days, default 7) and `sweep_ref_retention_days` (whole days, default 30). Loading SHALL refuse a negative value of either day key; 0 is legal and means no wait. `sweep_enabled` gates only the loop's automatic sweep; `lotan worktrees`, with or without `--apply`, runs either way. `sweep_grace_days` is the grace counted from the bead's close before unmerged or dirty work is saved and its tree removed, and also the mtime age after which non-goal scratch is removed. `sweep_ref_retention_days` is the age after which a hidden ref under `refs/shachar/reaped/` is deleted. `remove_on_archive` SHALL keep its meaning and default and SHALL NOT gate the sweep. No other sweep key exists; any further tunable is a code constant. `lotan config` SHALL print the three keys beside `remove_on_archive`.

#### Scenario: Defaults

- **WHEN** no layer sets the three keys
- **THEN** configuration loads with `sweep_enabled = true`, `sweep_grace_days = 7` and `sweep_ref_retention_days = 30`, and `lotan config` prints them

#### Scenario: Negative day value refused

- **WHEN** a layer sets `sweep_grace_days` or `sweep_ref_retention_days` below zero
- **THEN** loading fails with a configuration error naming the key

#### Scenario: Zero days

- **WHEN** a layer sets `sweep_grace_days = 0`
- **THEN** configuration loads and unmerged or dirty work of a closed bead is eligible for the sweep at once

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

When the tier ladder defines at least one tier, scheduler config load SHALL refuse a `[usage] auth_keys` provider that no tier binds, naming the layer that set `auth_keys` (or the built-in default), the provider, and the tier ladder. When the ladder defines no tier, `auth_keys` is not checked against it.

#### Scenario: Unbound fleet provider refused

- **WHEN** `auth_keys = ["anthropic", "google"]` and no tier binds `google`
- **THEN** loading fails with an error naming `auth_keys` and `google`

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

`.lotan/adapters/lifecycle.toml` and `.agents/lifecycle.toml` SHALL support `[release]` (`mode`: `none` | `release-please` | `workflow` | `command`, default `none`; `allowed`; `release_pr_merge`: `auto` | `human`, default `auto`; `workflow_name`; `workflows`; `command`; `timeout_minutes` `1..240`, default `45`). `Resolve` SHALL validate without running `command`, and `lotan verify` SHALL surface errors.

#### Scenario: Default core lifecycle resolves release mode `none`

- **WHEN** a repository defines no `.agents/lifecycle.toml`
- **THEN** `lifecycleconfig.Resolve` returns `release.mode = "none"`, `release.release_pr_merge = "auto"`, and `release.timeout_minutes = 45` with source `core`

#### Scenario: Repository overrides release mode to `release-please`

- **WHEN** `.agents/lifecycle.toml` sets `[release]` with `mode = "release-please"`, `release_pr_merge = "auto"`, and `workflow_name = "release-please"`
- **THEN** `lifecycleconfig.Resolve` returns those values with source `repo` and `lotan verify` passes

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
A committed `.agents/scheduler.toml` SHALL NOT define `[server]`, `[update]`, `[worker] harness`/`command`/`research_command`, `[worker.env_policy]`, `[worker.sandbox]`, `[usage.api_budget]`, `[notifications]`, `[tracker.external]`, or `[forge] token_env`. Any violation SHALL fail load before decode naming the offending key.

#### Scenario: Committed repo config cannot weaken workstation security or spend controls
- **WHEN** `.agents/scheduler.toml` sets `[worker.env_policy] mode = "inherit"`, `[worker.sandbox] backend = "none"`, `[update] auto_update = true`, `[server] enabled = true`, `[forge] token_env = "TOKEN"`, or `[usage.api_budget] max_usd_per_day = 1000`
- **THEN** `config.Load` refuses the committed layer before decode naming the offending key

### Requirement: Hardened `[server]` and decoupled `[update] auto_update` defaults
Built-in `[server]` defaults SHALL be `enabled = false`, `auto_start = false`, `address = "127.0.0.1:7420"`, and `token_file = "~/.lotan/server.token"`. Built-in `[update]` SHALL provide local-only `auto_update` defaulting to `false`, decoupled from `[reload] enabled`. All empty slices and maps in `lotan config` JSON SHALL render as `[]`/`{}`, never `null`.

#### Scenario: Reload stays enabled without automatic GitHub binary updates
- **WHEN** a release-build conductor runs with `[reload] enabled = true` and default `[update] auto_update = false`
- **THEN** local source/binary reload watching runs normally while the hourly GitHub release watch does not execute

### Requirement: Extended `lifecycle.toml` review policy, declarative hooks, and multi-layer resolution
`lifecycleconfig` SHALL resolve layers in order `Core` → `Global` (`~/.lotan/lifecycle.toml`) → `Repo` (`.agents/lifecycle.toml`) → `HomeLocal` (`~/.lotan/repos/<key>/lifecycle.toml`) → `Label`, supporting `[review]` (`stance = "pragmatic" | "enterprise" | "regulated"`, `rounds = 1..5`, `extra_personas`) and `[hooks]` (`pre_intake`, `pre_review`, `pre_pr`, `pre_merge` with kinds `command`, `skill`, `persona`, and `ask`).

#### Scenario: Multi-layer lifecycle hooks compose across global, repo, and home-local layers
- **WHEN** `~/.lotan/lifecycle.toml` declares a `pre_intake` `ask` hook and `.agents/lifecycle.toml` declares a `pre_pr` `command` hook and `[review] stance = "enterprise"`
- **THEN** `lifecycleconfig.ResolveLayered` returns both hooks in layer order, `review.stance = "enterprise"`, and defaults `review.rounds = 1` without executing any hook command

### Requirement: Corporate git hygiene, forge, and repository mode tables
`config.Load` SHALL accept `[repo] mode` (`"auto"` default, `"stealth"`, `"committed"`), `[worktree] epic_branch_template` (default `"epic/{id}"`), `[git]` (`merge_strategy`, `commit_signing`, `signoff`, `co_authored_by`, `pr_title_template`), and `[forge]` (`type`, `host`, local-only `token_env`, and `[forge.review_loop]` with `mode = "auto" | "ask" | "manual"` defaulting to `"auto"`, `max_rounds`, `ignore_authors`, `require_reviewer_allowlist`).

#### Scenario: Invalid git or review-loop enum value is refused naming the key
- **WHEN** a config layer sets `[git] merge_strategy = "fast-forward"` or `[forge.review_loop] mode = "always"`
- **THEN** `config.Load` refuses the configuration naming the offending key

### Requirement: Lifecycle architecture documentation table

`.lotan/adapters/lifecycle.toml`, `.agents/lifecycle.toml`, `~/.lotan/lifecycle.toml`, and `~/.lotan/repos/<key>/lifecycle.toml` SHALL support an optional `[architecture]` table with `path` (non-empty repository-relative path without leading `/`, `\`, `..` segments, or control characters; default `"ARCHITECTURE.md"`) and optional `guidance` (string; empty string clears lower layers). `lifecycleconfig.ResolveLayered` SHALL merge fields in `Core -> Global -> Repo -> HomeLocal` order with per-field `Source` attribution.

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

- **WHEN** `.agents/lifecycle.toml` enables Miro with `mode = "shared-board"`, `board_url`, and `section`, and `~/.lotan/repos/<key>/lifecycle.toml` sets `[architecture.miro] enabled = false`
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

### Requirement: Lifecycle UX table fields and layering

`.lotan/adapters/lifecycle.toml`, `.agents/lifecycle.toml`, `~/.lotan/lifecycle.toml`, and `~/.lotan/repos/<key>/lifecycle.toml` SHALL accept an optional `[ux]` table (`surface`, `paths`, `guidance`, `preview_command`, `preview_url`, `verify_command`, `screenshot_dir`). `lifecycleconfig.ResolveLayered` SHALL merge fields in `Core -> Global -> Repo -> HomeLocal` order with per-field `Source` attribution, default unset fields to `core` when `[ux]` is omitted, and never execute commands.

#### Scenario: Absent UX table resolves inactive core defaults

- **WHEN** no layer defines `[ux]`
- **THEN** `lifecycleconfig.ResolveLayered` returns `ux.surface = nil`, `ux.paths = []`, and nil optional strings with `source = "core"`, adding no `ux-designer` entry to `package_owners`

#### Scenario: Home-local layer overrides or clears repo UX fields

- **WHEN** `.agents/lifecycle.toml` sets `ux.surface = "web"`, `ux.paths = ["internal/hubui/"]`, `ux.preview_url = "http://127.0.0.1:4173"`, and `ux.guidance = "repo"`, and `~/.lotan/repos/<key>/lifecycle.toml` sets `ux.preview_url = "http://127.0.0.1:5173"` and `ux.guidance = ""`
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

When effective `ux.paths` is non-empty, `lifecycleconfig.ResolveLayered` SHALL append `{persona: "ux-designer", engineer_tier: "none", paths: ux.paths.value, source: ux.paths.source}` to `package_owners`. If `.agents/overlay/overlay.toml` also registers a `package_owner = true` persona named `ux-designer`, resolution SHALL refuse the duplicate owner registration.

#### Scenario: Web repository binds `ux-designer` package ownership

- **WHEN** `.agents/lifecycle.toml` sets `[ux]` with `surface = "web"` and `paths = ["internal/hubui/"]`
- **THEN** `lifecycleconfig.ResolveLayered` includes `{persona: "ux-designer", engineer_tier: "none", paths: ["internal/hubui/"], source: "repo"}` in `package_owners`

#### Scenario: Duplicate ux-designer owner between `[ux]` and overlay manifest is refused

- **WHEN** `.agents/lifecycle.toml` sets `[ux]` with `surface = "web"` and `paths = ["web/"]` and `.agents/overlay/overlay.toml` declares `[personas.ux-designer]` with `package_owner = true`
- **THEN** `lifecycleconfig.ResolveLayered` returns an error naming the duplicate `ux-designer` package owner
