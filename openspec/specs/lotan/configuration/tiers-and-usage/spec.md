# lotan/configuration/tiers-and-usage Specification

## Purpose
Tier ladder, `[top_tier]`, spawn budgets, `[usage]` billing and fallback, `[selection]`, `[worker]` model/effort/persona/command keys, and `[telemetry]` source and attribute configuration.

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

### Requirement: Worker research persona key
The `[worker]` configuration table SHALL support a `research_persona` string key naming the persona used to resolve `{model}` and `{effort}` for scheduler-dispatched Research panes, defaulting to `"architect"`. It SHALL be validated with the same persona-name rules as `orchestrator_persona` and surfaced by `lotan config`.

#### Scenario: Default research_persona when unset
- **WHEN** configuration is loaded without setting `[worker] research_persona`
- **THEN** `Worker.ResearchPersona` defaults to `"architect"`

#### Scenario: Invalid research_persona is refused
- **WHEN** `[worker] research_persona` is set to an invalid persona name or a model ID
- **THEN** configuration loading fails with a configuration error naming `worker.research_persona`

### Requirement: Telemetry has one namespace and no `[telemetry] namespace` key
Telemetry SHALL emit in the `lotan` namespace only. `[telemetry]` SHALL NOT define a `namespace` key; a layer that sets `namespace` is refused as an unknown key.

#### Scenario: `[telemetry] namespace` is refused
- **WHEN** a configuration layer sets `[telemetry] namespace = "lotan"`
- **THEN** configuration loading refuses the unknown `telemetry.namespace` key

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

### Requirement: Optional local-only `[worker] acceptance_command` configuration

The `[worker]` table SHALL accept an optional local-only `acceptance_command` argv list (refused in the committed `.agents/lotan.toml` layer like `command` and `research_command`). When unset, acceptance panes SHALL fall back to `[worker] command` with `AcceptanceGrantsSentence` expanded into `{grants}`. Both `acceptance_command` and `AcceptanceGrantsSentence` SHALL contribute to the worker prompt fingerprint.

#### Scenario: Committed `[worker] acceptance_command` is refused

- **WHEN** committed `.agents/lotan.toml` sets `[worker] acceptance_command = ["pi", "..."]`
- **THEN** configuration loading refuses it naming `worker.acceptance_command`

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
