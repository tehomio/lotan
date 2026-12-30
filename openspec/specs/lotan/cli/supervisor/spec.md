# lotan/cli/supervisor Specification

## Purpose
Supervisor and hub-backed operator CLI commands: `lotan supervisor` runtime, plugins, alerts, heartbeat, attach, triage, PR/epic/vault controls, `lotan-server token`, `lotan vault probe`, and `lotan security`.

## Requirements
### Requirement: Read-only `lotan supervisor renovate [--json]` command
`lotan supervisor` SHALL accept the `renovate` subcommand (`lotan supervisor renovate [--json]` and `lotan --json supervisor renovate`). It SHALL be strictly read-only (creating no files or directories), resolve layered repo config when inside a git repo or given `--repo`/`--config` (else fall back to `config.LoadSupervisorRenovate(home)` with `scope: "user"`), and emit schema `"lotan.supervisor.renovate/v1"` in JSON mode or a concise summary in text mode.

#### Scenario: Repo-scoped JSON resolution reflects per-repo overrides
- **WHEN** `lotan --repo <root> supervisor renovate --json` runs with `~/.lotan/config.toml` enabling `[supervisor.renovate]` and `~/.lotan/repos/<key>/config.toml` overriding `auto_merge_majors = true`
- **THEN** stdout is valid JSON with `schema: "lotan.supervisor.renovate/v1"`, `scope: "repo"`, `repo_root: <root>`, `enabled: true`, `active: true`, `auto_merge_majors: true`, `state_file` under `~/.lotan/supervisor/renovate-state.json`, and exit code `0`

#### Scenario: Outside-git invocation falls back to user-global scope
- **WHEN** `lotan supervisor renovate --json` runs outside any git repository without `--repo` or `--config`
- **THEN** stdout reports `scope: "user"`, `repo_root: ""`, and the user-global `[supervisor.renovate]` settings (or defaults with `enabled: false`, `active: false`), exiting `0`

#### Scenario: Invalid or committed-layer Renovate config exits non-zero
- **WHEN** `lotan --repo <root> supervisor renovate --json` runs against a repo whose committed `.agents/lotan.toml` defines `[supervisor.renovate]` or whose local config has an invalid `merge_method`
- **THEN** the command prints the config error to stderr and exits with code `2`

### Requirement: Unified read-only `lotan supervisor plugins [--json]` command
`lotan supervisor` SHALL accept `plugins [--json]` (and `lotan --json supervisor plugins`). It SHALL be read-only, resolve layered repo config inside a git repo or with `--repo`/`--config` (else `config.LoadSupervisor(home)` with `scope: "user"`), and emit `"lotan.supervisor.plugins/v1"` JSON or scrubbed text listing all nine built-in plugins alphabetically followed by custom plugins alphabetically.

#### Scenario: Unified JSON output surfaces built-in and custom plugins with effective state
- **WHEN** `lotan --repo <root> supervisor plugins --json` runs with `[supervisor.closeout] enabled = true` and an enabled custom plugin `[supervisor.plugins.backups]` with `skill = "~/skills/backups.md"`
- **THEN** stdout is valid JSON with `schema: "lotan.supervisor.plugins/v1"`, `scope: "repo"`, `repo_root: <root>`, all nine built-in plugins sorted by `name` (with `closeout` having `enabled: true, active: true, kind: "builtin", cli_verb: "closeout"` and the other eight having `enabled: false, active: false`), followed by `backups` (`kind: "custom", enabled: true, active: true`, expanded `skill` path, and `config`), and exit code `0`

#### Scenario: Outside-git invocation falls back to user-global scope
- **WHEN** `lotan supervisor plugins --json` runs outside any git repository without `--repo` or `--config`
- **THEN** stdout reports `scope: "user"`, `repo_root: ""`, and the user-global built-in and custom plugins from `~/.lotan/config.toml` (or built-in defaults when absent), exiting `0`

#### Scenario: Invalid or committed-layer supervisor config exits 2
- **WHEN** `lotan --repo <root> supervisor plugins --json` runs against a repo whose committed `.agents/lotan.toml` defines any `[supervisor.*]` key or whose local config fails validation
- **THEN** the command prints the config error to stderr and exits with code `2`

### Requirement: Dedicated read-only `lotan supervisor <verb> [--json]` subcommands for every built-in plugin
`lotan supervisor` SHALL provide read-only subcommands for all nine built-in plugins (`alerts`, `renovate`, `closeout`, `deploy`, `self-release`, `vault`, `host-hygiene`, `unblock`, `defects`), each emitting `"lotan.supervisor.<verb>/v1"` JSON or compact text, resolving repo vs user scope without creating files, and exiting `2` on invalid or committed-layer config.

#### Scenario: Each new built-in plugin subcommand emits its versioned JSON schema
- **WHEN** `lotan --repo <root> supervisor <verb> --json` runs for each of `closeout`, `deploy`, `self-release`, `vault`, and `host-hygiene`
- **THEN** stdout is valid JSON carrying `schema: "lotan.supervisor.<verb>/v1"`, `scope: "repo"`, `repo_root: <root>`, `enabled`, `active`, `skill`, and the plugin's effective settings (with expanded paths for `source_repo` and `tmp_dir`), exiting `0`

#### Scenario: Existing `alerts` and `renovate` subcommands remain backwards-compatible
- **WHEN** `lotan supervisor alerts --json` or `lotan supervisor renovate --json` runs
- **THEN** stdout preserves the `lotan.supervisor.alerts/v1` and `lotan.supervisor.renovate/v1` schemas and field sets unchanged

### Requirement: Managed interactive supervisor lifecycle (`lotan supervisor start|stop|status|attach`)
`lotan supervisor` SHALL provide `start`, `stop`, `status`, and `attach`. `start` SHALL launch `[supervisor] command` in an interactive multiplexer pane (refusing `headless` or unset command with exit `2`), enforcing a single live supervisor per host by default after pruning dead registry panes. `stop` SHALL close the target pane(s) and clear their registry entries; `status` SHALL report live supervisors (`lotan.supervisor.status/v1`); `attach` SHALL focus the live pane.

#### Scenario: Singleton supervisor start is idempotent and prunes dead panes
- **WHEN** `[supervisor] command = ["pi", "/skill:lotan-supervisor"]` is configured and `lotan supervisor start` runs
- **THEN** it launches one interactive multiplexer pane, records it in `~/.lotan/supervisor/registry.json`, and a second `lotan supervisor start` exits `0` reporting `already_running` without launching a second pane
- **AND** if that pane is closed externally, a subsequent `lotan supervisor start` prunes the dead registry entry and launches a replacement pane

### Requirement: `lotan supervisor alerts` inspects resolved alert-watch configuration
`lotan supervisor alerts [--json]` (accepting global or subcommand `--json`) SHALL inspect effective `[supervisor.alerts]` config read-only without creating files or directories. In a repository (`--repo`, `$LOTAN_REPO`, `--config`, `$LOTAN_CONFIG`, or inside Git) it SHALL load full repo-layered config (`scope: "repo"`, inheriting `repo_root` when `target_repo` is unset); outside Git it SHALL load `~/.lotan/config.toml` (`scope: "user"`). Invalid or committed-layer-refused config SHALL exit `2`.

#### Scenario: Active repo-scoped alert source inherits `--repo` as target repository
- **WHEN** `~/.lotan/config.toml` configures `[supervisor.alerts]` `enabled = true` with one enabled `discord`/`mcp` source omitting `target_repo`, and `lotan --repo /path/to/repo supervisor alerts --json` runs
- **THEN** it exits `0` and emits `lotan.supervisor.alerts/v1` with `scope: "repo"`, `enabled: true`, `active: true`, `state_file` ending in `/.lotan/supervisor/alerts-state.json`, and that source's `target_repo` equal to the resolved `/path/to/repo`

#### Scenario: Disabled or source-less configuration reports `active: false`
- **WHEN** no `[supervisor.alerts]` table is configured (or all configured sources have `enabled = false`) and `lotan supervisor alerts --json` runs outside any Git repository
- **THEN** it exits `0` with `scope: "user"`, `active: false`, and `sources` rendered as a JSON array (never `null`)

#### Scenario: Committed-layer alert config fails with exit 2
- **WHEN** `.agents/lotan.toml` defines `[supervisor.alerts] enabled = true` and `lotan supervisor alerts --json` runs in that repository
- **THEN** it exits `2` with an error naming `supervisor.alerts.enabled` and the local layer

### Requirement: `lotan supervisor alerts --json` emits `lotan.supervisor.alerts/v1`
With `--json`, `lotan supervisor alerts` SHALL emit a deterministic `lotan.supervisor.alerts/v1` object containing `schema`, `scope`, `repo_root`, `enabled`, `active`, `state_file`, `poll_interval_seconds`, `lookback_hours`, `drain_mode`, `max_drain_priority`, and `sources` (sorted by `name`, `[]` when empty, with effective `target_repo`, `channel_repos`, `drain_mode`, and `max_drain_priority`).

#### Scenario: Sources are sorted deterministically with effective drain overrides
- **WHEN** two sources `zeta` and `alpha` are configured and `alpha` sets `drain_mode = "ask"` while top-level `drain_mode = "auto"`
- **THEN** `sources` lists `alpha` before `zeta`, with `alpha.drain_mode == "ask"` and `zeta.drain_mode == "auto"`

### Requirement: `lotan supervisor heartbeat` maintains the local same-host supervisor registry
`lotan supervisor heartbeat` SHALL record the supervisor's identity, host, terminal ID, multiplexer backend, session, and timestamp in `~/.lotan/supervisor/registry.json` (`0600` inside `0700` `~/.lotan/supervisor/`) on every heartbeat, and `--offline` SHALL remove that entry, whether `[server] enabled` is `true` or `false`. On `herdr-core`, heartbeat SHALL best-effort stamp `lotan.supervisor=<id>` on the terminal (`--offline` clears it). Hub HTTP heartbeats SHALL continue only when `[server] enabled` is `true`.

#### Scenario: Hub-less heartbeat still registers the local supervisor pane
- **WHEN** `[server] enabled = false` and `HC_TERMINAL_ID=term-7 lotan supervisor heartbeat --id sup-1` runs
- **THEN** it exits `0` without making any HTTP request, `~/.lotan/supervisor/registry.json` (`0600`) records `sup-1` with `terminal_id: "term-7"` and `mux_backend: "herdr-core"`, and `lotan.supervisor=sup-1` is stamped on `term-7`
- **AND** a subsequent `lotan supervisor heartbeat --id sup-1 --offline` removes `sup-1` from `~/.lotan/supervisor/registry.json` and clears `lotan.supervisor` on `term-7`

### Requirement: `lotan supervisor run` runs the managed supervisor runtime
`lotan supervisor run [--id ID]` SHALL start the Lotan-managed supervisor runner using local `[supervisor.runtime]` configuration, maintain `~/.lotan/supervisor/runtime-state.json` and the local supervisor registry, execute deterministic maintenance loops without invoking the LLM on quiet cycles, drive the configured harness subprocess (`agy acp` by default, or `pi --mode rpc` when `harness = "pi"`), connect outbound to `lotan-server` when `[server] enabled` is `true`, and deregister cleanly on `SIGINT`/`SIGTERM`. Invalid config SHALL exit `2`.

#### Scenario: Opt-in `harness = "pi"` continues driving `pi --mode rpc`
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] harness = "pi"` and `lotan supervisor run --id sup-pi` runs
- **THEN** the runner launches `pi --mode rpc --model anthropic/claude-opus-5-5` with the Pi RPC driver

#### Scenario: Clean shutdown deregisters supervisor and removes attach socket
- **WHEN** `lotan supervisor run --id sup-1` receives `SIGTERM`
- **THEN** it stops the harness subprocess, removes `sup-1` from the local supervisor registry, closes its local attach socket, and exits `0`

#### Scenario: Unreachable or older hub does not prevent local operation
- **WHEN** `[server] enabled = true` and the hub is unreachable or returns gRPC `Unimplemented` for `SupervisorConnect`
- **THEN** `lotan supervisor run` remains running, continues deterministic loops, and accepts local `lotan supervisor attach` connections

### Requirement: `lotan supervisor attach` attaches a local TUI to a running supervisor
`lotan supervisor attach [--id ID]` SHALL connect to the running supervisor's private Unix domain socket, display the current context meter, active skills/plugins, in-flight subagents, pending approvals, and live chat/wake stream, and allow the operator to send chat messages, approve or reject pending prompts, and trigger manual context trim or session recycle. Missing or inaccessible sockets SHALL exit non-zero with a clear diagnostic.

#### Scenario: Operator sends a message and approves a pending prompt via attach
- **WHEN** a running supervisor has a pending deploy approval and an operator connects with `lotan supervisor attach` and submits an approval decision
- **THEN** the decision is delivered over the Unix socket, persisted in `runtime-state.json`, and wakes the supervisor runtime

### Requirement: Non-secret OIDC projections in `lotan supervisor alerts --json` and `lotan config --json`
When an alert source configures `[supervisor.alerts.sources.<name>.oidc]`, `lotan supervisor alerts --json` (as well as `lotan supervisor plugins --json`) and `lotan config --json` SHALL project an `oidc` object on that source containing `issuer` (when set), `token_url` (when set), `client_id_env`, `client_secret_env`, `token_auth_method`, `scopes` (as a JSON array, never `null`), and `audience` (when set). Both `client_id_env` and `client_secret_env` SHALL be projected strictly as environment variable names — read-only CLI commands SHALL never resolve their values or emit access tokens. Sources without `[...oidc]` SHALL omit the `oidc` key.

#### Scenario: `lotan supervisor alerts --json` and `lotan config --json` project env var names only
- **WHEN** an operator configures `[supervisor.alerts.sources.zaphon.oidc]` with `client_id_env = "ZAPHON_OIDC_CLIENT_ID"` and `client_secret_env = "ZAPHON_OIDC_CLIENT_SECRET"` while those env vars are set in the process environment
- **THEN** both `lotan supervisor alerts --json` and `lotan config --json` exit `0`, emit `oidc.client_id_env` and `oidc.client_secret_env` as the variable names, and never include the environment variable values or any access token in stdout or stderr

#### Scenario: Sources without OIDC omit the `oidc` field
- **WHEN** an alert source uses `credential_env` or `transport = "mcp"` without `[...oidc]`
- **THEN** `lotan supervisor alerts --json` and `lotan config --json` omit the `oidc` field on that source

### Requirement: `lotan-server token` administration subcommands and serve flags
`lotan-server` SHALL provide `lotan-server token mint --name <name> --repos <csv> [--role worker]`, `lotan-server token list`, and `lotan-server token revoke <name-or-id>` operating against the configured hub store (`--db-driver`, `--db-dsn`), printing a newly minted raw token once to stdout and never printing raw secrets on `list`. `lotan-server serve` SHALL accept `--db-driver`, `--db-dsn`, `--lease-ttl`, `--lease-ack-timeout`, `--dispatch-interval`, `--strict-worker-auth`, `--auth-config`, `--repos-config`, and `--workspace-dir` (with matching `LOTAN_SERVER_*` environment defaults).

#### Scenario: `lotan-server token mint` stores only a hash and prints the secret once
- **WHEN** an operator runs `lotan-server token mint --name ci-mac --repos org/app` followed by `lotan-server token list`
- **THEN** `mint` outputs the raw bearer token once and exits `0`, and `list` displays `ci-mac` and its repo scope without outputting the raw token

### Requirement: Complete production backings in `lotan supervisor run`
`lotan supervisor run` SHALL wire production adapters for all nine built-in supervisor plugins (`closeout`, `unblock`, `deploy`, `self_release`, `alerts` with OIDC and beads, `renovate` with fix beads and multi-repo `ClientID`, `vault`, `host_hygiene`, and `defects` with its standalone defect store, defect beads and inbound revert poll), `StatusCollector`, durable approvals, `LivePluginRegistry` in repo and user scopes, and `CustomPluginFlow` for custom `command` hooks.

#### Scenario: Every enabled built-in plugin runs with wired production adapters
- **WHEN** all nine built-in supervisor plugins and `status_interval_sec` are enabled in `lotan supervisor run`
- **THEN** `ValidateRunnerWiring` passes in both repository and user scopes with non-nil production backings for every plugin, `StatusCollector`, and `LivePluginRegistry`

### Requirement: Fail-fast startup invariant for static defects with non-fatal transient outages
Before starting the harness, attach socket, or local registration, `lotan supervisor run` SHALL exit `2` on invalid config, any enabled built-in plugin missing production adapter wiring (including enabled Vault without a resolved address), or any enabled custom plugin whose `skill` file is missing, unreadable, or relative outside repo scope. Transient Vault, Hub, GitHub, or tracker outages SHALL warn and wake without crashing.

#### Scenario: Enabled custom plugin with missing skill file fails fast with exit `2`
- **WHEN** an operator enables `[supervisor.plugins.backups]` pointing to a nonexistent `skill` file and runs `lotan supervisor run`
- **THEN** `lotan supervisor run` exits `2` naming `supervisor.plugins.backups.skill` without starting the harness or creating the attach socket

#### Scenario: Enabled Vault plugin with no address fails fast with exit `2`
- **WHEN** `[supervisor.vault] enabled = true` with no `address`, no `VAULT_ADDR`, and no deprecated `vault_address`
- **THEN** `lotan supervisor run` exits `2` naming `supervisor.vault.address` without starting the harness

#### Scenario: Unreachable Hub or Vault is non-fatal at startup
- **WHEN** `[server] enabled = true` points to an unreachable Hub and `[supervisor.vault] enabled = true` points to an unreachable loopback Vault URL
- **THEN** `lotan supervisor run` starts normally, serves the attach socket, logs/wakes on transient failures, and continues running

### Requirement: Pure-Go Vault HTTP token renewal in `lotan supervisor run`
When `[supervisor.vault] enabled = true`, `lotan supervisor run` SHALL renew local Vault tokens via `lookup-self` and `renew-self` over `internal/netutil` (proxy/CA/`VAULT_NAMESPACE`-aware, redirects disabled, TLS verified, no `vault` binary). Address precedence SHALL be `[supervisor.vault] address` -> `VAULT_ADDR` -> deprecated `vault_address`; token precedence (symlink-free, read fresh per pass) SHALL be `token_file` -> `VAULT_TOKEN` -> `~/.vault-token`, never exposing token bytes.

#### Scenario: Renewable Vault token renews quietly without waking the LLM
- **WHEN** `[supervisor.vault] enabled = true` and Vault answers `200` (`renewable: true`) to `lookup-self` and `200` to `renew-self`
- **THEN** the pass completes with zero LLM wakes and never writes the token to logs, errors, state, or the harness environment

#### Scenario: Non-renewable, missing, or expired token respects `escalate_interactive_auth`
- **WHEN** the Vault token is missing, non-renewable, or Vault answers `403` to `lookup-self`
- **THEN** the renewer returns `ErrVaultReauth`, emitting a single `"vault:reauth"` wake if `escalate_interactive_auth = true`, or logging quietly with zero wakes if `escalate_interactive_auth = false`

### Requirement: `lotan supervisor vault --json` projects non-secret Vault settings
`lotan supervisor vault [--json]` and `lotan supervisor plugins [--json]` SHALL include the non-secret `address` and expanded `token_file` fields of `[supervisor.vault]` without reading or echoing any token value.

#### Scenario: `lotan supervisor vault --json` shows `address` and `token_file` without reading tokens
- **WHEN** `[supervisor.vault]` sets `address = "https://vault.internal:8200"` and `token_file = "~/.config/vault/token"`
- **THEN** `lotan supervisor vault --json` prints `address` and the home-expanded `token_file` and never opens the token file

### Requirement: Supervisor `unblock` flow emits `epic-wedged` escalation wakes

`supervisorflows.UnblockFlow` SHALL include `"epic-wedged"` in `LevelKinds()` and emit one deduplicated `escalate`-severity wake (`unblock|epic-wedged|<client_id>|<epic>`) per wedged epic drain reported by its `UnblockSource`, carrying `epic`, `reason`, `blocked`, and `needs_human` in `facts`. `prodUnblockSource` SHALL populate `WedgedEpics` from `drainstatus.Measure` locally and from `DrainView.wedged` remotely, and SHALL skip local journal drains when `[server] mode = "worker"`.

#### Scenario: Wedged epic drain produces a single deduplicated `epic-wedged` wake

- **WHEN** `UnblockFlow.Tick` receives a client reporting wedged epic `E`
- **THEN** it emits one `WakeException` with `flow: "unblock"`, `kind: "epic-wedged"`, `severity: "escalate"`, `target: "E"`, and `dedup_key: "unblock|epic-wedged|<client_id>|E"`

#### Scenario: Remote Hub client wedged drain surfaces via `prodUnblockSource.remote` and worker local journals are skipped

- **WHEN** `prodUnblockSource.remote` reads a Hub client `BoardView` whose drain `E` has `wedged: true` and zero `outside` blockers, and `prodUnblockSource.localDrains` inspects a checkout configured with `[server] mode = "worker"`
- **THEN** `remote` populates `WedgedEpics` for `E` and `localDrains` returns empty without reading stale local journal drains

### Requirement: Supervisor status collector surfaces wedged standalone drains as anomalies

`assembleStatus` (`internal/cli/supervisor_status.go`) SHALL emit one scrubbed, key-stable `status:wedged:<label>:<epic>` anomaly for each unfinished standalone board drain with `wedged == true`, alongside `UnblockFlow`'s `WakeEpicWedged`, and SHALL omit the anomaly once the drain finishes or is no longer wedged.

#### Scenario: Wedged standalone drain raises a stable `status:wedged:` anomaly

- **WHEN** `prodStatusCollector.Collect` observes an unfinished drain `d-1` with `wedged: true` and a `wedgedReason` containing terminal escapes
- **THEN** the returned `StatusReport` includes anomaly key `status:wedged:<label>:d-1` with a control-scrubbed summary, and omits the anomaly once `wedged` becomes `false` or `done` becomes `true`

### Requirement: Local supervisor deploy source withholds `post-merge` deploy beads until integration lands

`prodDeploySource` (`internal/cli/supervisor_deploy_adapter.go`) SHALL compute `selection.PostMergeSet` for every active local epic drain whose closeout is not in stage `CloseoutPostMerge` and SHALL mark those unfinished deploy beads `Unblocked: false` so `DeployFlow` neither publishes a pending approval card nor dispatches them before `epic/<id>` lands on `base_ref`.

#### Scenario: Unintegrated `post-merge` deploy bead stays withheld in `prodDeploySource`

- **WHEN** a local epic drain has not reached `CloseoutPostMerge` and contains an open `deploy` + `post-merge` child with zero open `blocks` dependencies
- **THEN** `prodDeploySource.Deploys` reports `Unblocked: false` for that bead until the epic drain transitions to `CloseoutPostMerge`

### Requirement: Server-backed PR override merge, branch sync, and dependency filters in `lotan supervisor pr`

`lotan supervisor pr` SHALL support `pr list --hub-repo R [--held | --deps] [--json]` (mutually exclusive filters), `pr merge --hub-repo R --head-sha SHA [--override] [--json] NUMBER` (sending `"override": true` for direct human admin merge while preserving `patch-only`), and `pr update-branch --hub-repo R [--head-sha SHA] [--json] NUMBER` calling `POST /api/v1/repos/{repoId}/prs/{number}/update-branch`.

#### Scenario: Admin merges a held PR directly with `--override` and updates a behind branch

- **WHEN** an operator runs `lotan supervisor pr merge --hub-repo org/app --head-sha <sha> --override 42` or `lotan supervisor pr update-branch --hub-repo org/app --head-sha <sha> 42`
- **THEN** the CLI sends `"override": true` to `POST .../prs/42/merge` or posts to `POST .../prs/42/update-branch` and prints a concise summary (or raw JSON under `--json`)

#### Scenario: Conflicting `pr list` filter flags exit `2`

- **WHEN** an operator runs `lotan supervisor pr list --hub-repo org/app --held --deps`
- **THEN** the command refuses the mutually exclusive flags and exits `2` without contacting the hub

### Requirement: `agy` ACP driver semantics in `lotan supervisor run`
Under `harness = "agy"`, `lotan supervisor run` SHALL drive `agy acp` over stdio JSON-RPC 2.0, inject supervisor skill guidance via `session/new` `_meta.antigravity.systemPrompt.append`, cancel unexpected `session/request_permission` callbacks fail-closed, queue mid-turn `Steer` as an immediate follow-up, map `usage_update` to `EventContextStats`, return `ErrTrimUnsupported` on `/trim`, and defer-recycle (`NewSession`) whenever `used > trim_high_tokens`.

#### Scenario: Default `lotan supervisor run` drives `agy acp` and recycles cleanly above `trim_high_tokens`
- **WHEN** `lotan supervisor run --id sup-1` starts with default `[supervisor.runtime]` config and `agy acp` emits `usage_update` with `used > trim_high_tokens`
- **THEN** the runner launches `agy acp --dangerously-skip-permissions`, initializes a session with `model = "gemini-4-neon-high"` and supervisor skill guidance in `_meta.antigravity.systemPrompt.append`, records the context meter, and performs a clean `session/close` + `session/new` recycle once no turn, subagent, or approval is active

#### Scenario: Mid-turn `Steer` queues as follow-up and unexpected permission callbacks fail closed
- **WHEN** an operator sends a chat message while an `agy acp` turn is active and the server emits a `session/request_permission` request
- **THEN** the driver immediately replies with a cancelled permission outcome and delivers the operator's message as the next `session/prompt` once the active turn settles

### Requirement: Harness-aware interactive prompt panes and legacy start hint
Interactive prompt panes spawned by `lotan supervisor run` SHALL launch `PromptCommand()` with the prompt-file instruction appended as the final argument and SHALL instruct the agent to call `ask_question` for `agy` or `ask_user_question` for `pi` (derived from `harness`, overridden when `interactive_prompt_command[0]` basename is explicitly `pi` or `agy`). When `[supervisor] command` is unset, `lotan supervisor start` SHALL exit `2` suggesting `["lotan", "supervisor", "run"]`.

#### Scenario: Default `agy` prompt pane invokes `agy -i` and instructs `ask_question`
- **WHEN** `lotan supervisor run` opens an interactive prompt pane under default `harness = "agy"` for a pending worker question or deploy approval card
- **THEN** the pane argv runs `agy --model gemini-4-hydrogen-low --mode auto -i "<instruction naming private prompt file>"` with Hub/Vault credentials unset, and the private prompt file instructs the agent to use `ask_question`

#### Scenario: Explicit `pi` override keeps `ask_user_question`
- **WHEN** `[supervisor.runtime] interactive_prompt_command = ["pi", "--model", "anthropic/claude-opus-5-5"]` is configured under `harness = "agy"`
- **THEN** the private prompt file instructs the agent to use `ask_user_question`

### Requirement: Thin supervisor read-only inspection and governed remediation CLI verbs

`lotan supervisor` SHALL expose server-backed read-only verbs (`fleet`, `repos`, `drains`, `leases`, `bead list`, `bead show`, `run pane`, `run logs`) and governed mutating verbs (`drain add`, `clear-exhausted`, `kill-pane`, `lease abort`, plus `--dedup-key`, `--fixes-bead`, and `--override` on `bead create`). All verbs SHALL support `--json`, scrub terminal sequences in text output, preserve `lotan supervisor run [--id ID]`, and exit `0`/`1`/`2`.

#### Scenario: `lotan supervisor run pane` and `run logs` dispatch cleanly without breaking `lotan supervisor run`

- **WHEN** a caller runs `lotan supervisor run pane --client c1 --lines 80 run-1 --json` or `lotan supervisor run logs --client c1 run-1 --json`
- **THEN** the CLI queries the Hub's `/pane-tail` or `/events` endpoint and prints the JSON response
- **AND** `lotan supervisor run` with no sub-verb or with `--id` continues to launch the supervisor runtime

### Requirement: Local supervisor triage extension and escalation promotion CLI controls

`lotan supervisor` SHALL expose `triage extend <id>` (schema `lotan.supervisor.triage/v1`), `escalation list --disposition triaging`, and `escalation update --escalate <id>` to manage `"triaging"` records in `runtime-state.json` without duplicating server actions.

#### Scenario: `lotan supervisor triage extend` grants a single extension and refuses a second

- **WHEN** a supervisor runs `lotan supervisor triage extend <id> --json` on an active `"triaging"` escalation or question
- **THEN** the first invocation extends the deadline by `triage_extend_seconds`, sets `triage_extended: true`, and exits `0`
- **AND** a second invocation for the same ID exits `1` without extending the deadline further

### Requirement: `lotan supervisor epic waive` records `head_sha`-pinned acceptance waivers

`lotan supervisor` SHALL provide `epic waive --hub-repo R --head-sha SHA --reason TEXT [--json] EPIC_ID` (calling the hub's `RoleAdmin`-only waiver endpoint) and `epic waive --local --head-sha SHA --reason TEXT [--json] EPIC_ID` (updating local epic bead metadata `acceptance_json` and journalling `epic.acceptance_waived` in standalone mode). Empty reasons or non-40-hex SHAs SHALL exit `2`.

#### Scenario: Local standalone waiver unblocks an epic for the waived `head_sha`

- **WHEN** an operator runs `lotan supervisor epic waive --local --head-sha <40-hex> --reason "Emergency hotfix verified manually" --json lotan-abc`
- **THEN** `lotan-abc`'s metadata `acceptance_json` records `status = "waived"` with the exact `head_sha`, reason, and timestamp, `epic.acceptance_waived` is journalled on `_scheduler`, and the command exits `0`

### Requirement: The supervisor runtime uses its own hub token

`lotan supervisor run`, and `lotan supervisor` verbs inside its harness, SHALL use the configured supervisor token before any admin token, however it was configured. Without one they SHALL use the admin token, warn once per process and report `hub_credential: "admin-fallback"` in `lotan supervisor status --json`. A configured but unreadable supervisor token file SHALL be an error with no fallback.

#### Scenario: Fallback to an admin token warns

- **WHEN** no supervisor token is configured and `lotan supervisor run` connects with the admin token
- **THEN** it keeps working, prints the warning and reports `admin-fallback`

#### Scenario: An unreadable supervisor token stops the command

- **WHEN** `[server] supervisor_token_file` names a file with mode `0644`
- **THEN** the command fails naming the file and sends no request

#### Scenario: A token path from the environment reaches the harness

- **WHEN** the supervisor token file is set only through `$LOTAN_HUB_SUPERVISOR_TOKEN_FILE` and the harness runs a `lotan supervisor` verb
- **THEN** that verb uses the supervisor token, not the admin token

### Requirement: Built-in supervisor security plugin verb
`lotan` SHALL register `"security"` as a built-in supervisor plugin and expose `lotan supervisor security [--json]` (`lotan.supervisor.security/v1`) projecting effective local config with zero secret values.

#### Scenario: Supervisor plugin inventory includes security
- **WHEN** an operator runs `lotan supervisor plugins --json` and `lotan supervisor security --json`
- **THEN** `"security"` appears in the built-in plugin list and `supervisor security` emits `lotan.supervisor.security/v1` with zero secret values

### Requirement: Top-level lotan security CLI subcommands
`lotan` SHALL expose `lotan security status|list|show|record|audit|rotate` (`lotan.security.cli/v1`). `record` SHALL parse and synchronously redact findings locally before posting to Hub (or writing standalone `security.sqlite`), and `rotate` SHALL require Hub admin access and refuse cleanly in standalone mode.

#### Scenario: Standalone rotate refuses without Hub
- **WHEN** an operator runs `lotan security rotate --rule kv-app` with `[server] enabled = false`
- **THEN** the command exits non-zero explaining that credential rotation executes only on `lotan-server`

### Requirement: Server-backed `lotan supervisor vault status|probe|seed` and deploy pre-flight flags

`lotan` SHALL expose `lotan supervisor vault status|probe|seed` (`--hub-repo`, `--json`) calling `/api/v1/repos/{repoId}/vault/*` without touching local `vault` binaries or token files, while bare `lotan supervisor vault [--json]` SHALL retain its `lotan.supervisor.vault/v1` plugin output. `lotan supervisor deploy run` SHALL accept `--preflight-secret` and `--preflight-auto-seed` to forward additive `preflightVault` checks.

#### Scenario: Supervisor vault subcommands call Hub while bare `supervisor vault` keeps plugin view

- **WHEN** an operator or supervisor runs `lotan supervisor vault status --hub-repo org/repo --json`, `lotan supervisor vault probe --hub-repo org/repo --secret-id app-ssh --json`, and `lotan supervisor vault seed --hub-repo org/repo --secret-id app-ssh --json`
- **THEN** each command calls the corresponding Hub `/api/v1/repos/{repoId}/vault/*` route and prints the non-secret JSON document (or compact summary without `--json`)
- **AND** running bare `lotan supervisor vault --json` continues to print `lotan.supervisor.vault/v1` without contacting the Hub

### Requirement: Worker-scoped read-only `lotan vault probe` CLI command

`lotan` SHALL expose a top-level `lotan vault probe` command (`--secret-id` or `--mount`/`--path`, `--check-keys`, `--require-key`, `--reader-policy`, `--reader-auth-role`, `--reader-auth-mount`, `--timeout`, `--require-present`, `--json`) routed strictly over the run-directory IPC bridge to the host `lotan loop` worker stream. It SHALL require `$LOTAN_HUB_LEASE` (exiting `1` outside a hub-leased run) and SHALL refuse non-probe subcommands such as `lotan vault seed` with exit `2`.

#### Scenario: Sandboxed worker probes Vault through IPC and cannot invoke seed

- **WHEN** an agent inside a hub-leased worker pane runs `lotan vault probe --secret-id app-ssh --json`
- **THEN** the command exchanges atomic IPC files in the run directory with the host loop, prints the `VaultProbeResponse` JSON with zero secret values, and exits `0` (or `1` if `--require-present` is set and `verdict != "present"`)
- **AND** running `lotan vault seed` exits `2` explaining seeding is supervisor/server-only
- **AND** running `lotan vault probe` without `$LOTAN_HUB_LEASE` exits `1`

### Requirement: Server-backed `lotan supervisor pr ready` CLI verb

`lotan` SHALL expose `lotan supervisor pr ready --hub-repo R --head-sha SHA --reason TEXT [--bead ID] [--approval ID] [--json] NUMBER`, calling `POST /api/v1/repos/{repoId}/prs/{number}/ready` with `{headSha, reason, beadId?, approvalId?}`. It SHALL require `--hub-repo`, `--head-sha`, `--reason`, and a positive integer `NUMBER` (exiting `2` before any HTTP request when missing or invalid), print `marked #N ready at <sha>` (or `#N was already ready at <sha>` when `alreadyReady` is true) in text mode or the hub JSON document with `--json`, and exit `1` on hub refusal with the hub's error code and an actionable hint (naming `approvalId` on `409 approval-required`).

#### Scenario: Supervisor marks a PR ready and receives an approval hint when gated

- **WHEN** an operator or supervisor runs `lotan supervisor pr ready --hub-repo r1 --head-sha abcdef1 --reason "green after fix" 12`
- **THEN** `lotan` sends `POST /api/v1/repos/r1/prs/12/ready` with `{"headSha":"abcdef1","reason":"green after fix"}` and prints `marked #12 ready at abcdef1` (or `#12 was already ready at abcdef1` when `alreadyReady` is true)
- **AND** when the hub refuses with HTTP `409 approval-required` carrying `approvalId`, `lotan` exits `1` and prints the refusal code and a hint naming `approvalId`

### Requirement: Standalone no-server watcher execution and hub-connected runner CLI

The `lotan` CLI SHALL provide a `watcher` command group supporting both no-server standalone execution and hub-connected runner/operator workflows: `lotan watcher run --config <path> [--db <path>] [--once] [--json]` executing built-in (`http`, `promql`, `loki`, `alertmanager`, `k8s`, `notifier`) and external (`external-http`, `external-exec`, `external-mcp`) plugins locally against SQLite without requiring `lotan-server`; `lotan watcher runner --hub <url> --token-file <path> --config <path>` connecting over `HubService.Connect` as `mode = "watcher-runner"`; and operator subcommands `status`, `incidents`, `show`, `checks`, `runners`, `trigger`, `approve`, and `reject` emitting versioned `lotan.watcher.*/v1` JSON documents with exit codes `0` (ok), `1` (runtime/operational failure), and `2` (usage/config error). External `external-exec` plugins SHALL invoke static executable paths directly with zero shell expansion, scrubbed environment variables, and bounded 64 KiB JSON responses.

#### Scenario: Standalone lotan watcher run executes built-in and external plugins over local SQLite without lotan-server

- **WHEN** an operator invokes `lotan watcher run --config <path> --db <sqlite-path> --once --json` with built-in and external (`external-http` and `external-exec`) plugins configured
- **THEN** `lotan` executes one full patrol cycle against the local SQLite v15 schema without contacting a hub or seeding `hub_repos`, enforces zero-shell env scrubbing and 64 KiB caps on `external-exec`, tracks pending Tier 1 approvals in `hub_incident_actions` (`status = "pending_approval"`), and emits a valid `lotan.watcher.run/v1` JSON report

#### Scenario: Dedicated lotan watcher runner connects to lotan-server over gRPC and executes dispatched WatchJobs

- **WHEN** `lotan watcher runner` starts with a `RoleWorker` token and local runner config
- **THEN** it registers `mode = "watcher-runner"` with its declared plugins and tags, automatically reconnects with heartbeats across hub restarts, executes dispatched `WatchJob`s with local `secret_ref` resolution, and reports scrubbed `WatchJobResult` frames

#### Scenario: Operator CLI inspects incidents, checks, runners, and decides local approvals with lotan.watcher.*/v1 JSON

- **WHEN** an operator runs `lotan watcher incidents|show|checks|status|approve|reject --json` against either a hub or `--local <db>`
- **THEN** the CLI outputs versioned `lotan.watcher.*/v1` JSON documents and exits `0` on success, `1` on operational failure, and `2` on invalid flags or config
