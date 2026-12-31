# lotan/configuration/supervisor-and-server Specification

## Purpose
Local-only `[supervisor.*]` and `[server]` configuration, standalone user-global loaders, alert sources and OIDC, Vault and host-hygiene sources of truth, budgets, defects, release-pipeline bounds, and server-side security and Vault policy.

## Requirements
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

### Requirement: Local-only supervisor token file

`[server] supervisor_token_file` SHALL name the file with the supervisor's hub token, overridden by `$LOTAN_HUB_SUPERVISOR_TOKEN_FILE`. It SHALL be local-only, SHALL follow the file rules of `admin_token_file`, and SHALL be unreadable inside a worker sandbox.

#### Scenario: A committed supervisor token path is refused

- **WHEN** a repository commits `[server] supervisor_token_file` in `.agents/lotan.toml`
- **THEN** configuration loading refuses it with exit code `2`

### Requirement: Local-only [supervisor.defects] and [update] rollback/soak policy

`[supervisor.defects]` (plugin #9, default disabled, caps, storm/recurrence windows, `drain_mode`) and `[update]` `soak_seconds` and `rollback_keep_snapshots` SHALL remain local-only and fail closed (exit `2`) if declared in committed `.agents/lotan.toml`. `--supervisor-config` SHALL add opt-in `[flows.defects]`, `[defects]`, `[defects.webhooks.<name>]`, and `[deploy.adapters.<name>]` verify/rollback/soak keys, failing exit `2` on invalid combinations.

#### Scenario: Committed [supervisor.defects] or [update] rollback key is refused
- **WHEN** committed `.agents/lotan.toml` defines `[supervisor.defects] enabled = true` or `[update] soak_seconds = 60`
- **THEN** `lotan` refuses the configuration before decode and exits `2` naming the key

#### Scenario: Server supervisor config refuses shell rollback command or soak without rollback
- **WHEN** `--supervisor-config` defines `[deploy.adapters.prod]` with `rollback_command = ["/bin/sh", "-c", "..."]` or `soak_window = "10m"` without `rollback_command`
- **THEN** `lotan-server serve` refuses startup and exits `2`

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
