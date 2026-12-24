## ADDED Requirements

### Requirement: Non-interactive Vault authentication methods in server configuration

`--supervisor-config` `[vault]` SHALL accept `auth_method` (`"token"` default, `"kubernetes"`, or `"approle"`), along with `k8s_role`, `k8s_mount` (default `"kubernetes"`), `k8s_jwt_file` (default `"/var/run/secrets/kubernetes.io/serviceaccount/token"`), `approle_mount` (default `"approle"`), `role_id_file`, `secret_id_file`, and `max_reauth_failures` (`1..20`, default `3`). Unknown keys, mixed credential modes, or missing required fields for the selected `auth_method` SHALL exit `2` at startup without echoing secrets. Repository files SHALL NOT set any of these.

#### Scenario: Missing Kubernetes role fails startup closed

- **WHEN** `lotan-server` starts with `[vault] auth_method = "kubernetes"` and no `k8s_role`
- **THEN** startup exits with code `2` naming `vault.k8s_role`

#### Scenario: Mixed token and AppRole credentials are refused

- **WHEN** `lotan-server` starts with `[vault] auth_method = "approle"` and both `token_file` and `role_id_file` set
- **THEN** startup exits with code `2` refusing conflicting Vault authentication settings

### Requirement: CI-brokered deploy adapters, blanket-auth floor, and lock keys

`--supervisor-config` `[deploy.adapters.<name>]` SHALL accept `kind` (`"local"` default or `"github_workflow"`), `workflow_repo`, `workflow_file`, `workflow_ref` (default `"main"`), `workflow_target`, `never_blanket` (default `false`), `lock_key`, and `lock_ttl`. A `github_workflow` adapter SHALL require `workflow_repo`, `workflow_file`, `workflow_target`, and a server `[forge]`, and SHALL refuse `command` or `vault_policy` with exit `2`. Invalid `lock_key` values SHALL exit `2`.

#### Scenario: CI-brokered deploy adapter refuses local command or Vault policy

- **WHEN** `--supervisor-config` declares `[deploy.adapters.tf-homelab]` with `kind = "github_workflow"` and `vault_policy = "tf-homelab"`
- **THEN** `lotan-server` exits with code `2` refusing `vault_policy` on a `github_workflow` adapter

### Requirement: Hub-mode supervisor disables local Vault renewal by default

`[supervisor.vault]` SHALL accept local-only `local_renew_in_hub_mode` (default `false`). When `[server] enabled = true`, `lotan supervisor run` SHALL disable local Vault token renewal unless `local_renew_in_hub_mode = true` is explicitly set.

#### Scenario: Hub-mode supervisor ignores local Vault token renewal by default

- **WHEN** `[server] enabled = true` and `[supervisor.vault] enabled = true` without `local_renew_in_hub_mode = true`
- **THEN** `lotan supervisor run` does not wire a local Vault renewer and leaves Vault token lifecycle exclusively to `lotan-server`

### Requirement: Operational host tuning settings in fleet target allowlist

The client's compiled fleet host-setting allowlist SHALL admit non-secret operational tuning keys targeting `~/.lotan/config.toml`, starting with `disk.gocache_max_gib` (finite float in `0.5..500.0`). Any key outside the compiled allowlist, or any credential, command, environment, server, or sandbox key, SHALL be refused without modifying `~/.lotan/config.toml`.

#### Scenario: Secret or command key in fleet target is refused

- **WHEN** a fleet target names `server.token_file` or `worker.command`
- **THEN** the host refuses the setting without modifying `~/.lotan/config.toml` and reports the refusal

## MODIFIED Requirements

### Requirement: Pluggable alert source validation

Each `[supervisor.alerts.sources.<name>]` (and server `--supervisor-config` `[alerts.sources.<name>]`) SHALL validate `<name>`, `provider` (`discord`|`datadog`|`slack`|`custom`), `transport` (`mcp`|`command`|`http`), transport fields (`server`, `command`, or safe `endpoint`), `credential_env`, `channel_patterns`, `exclude_channels`, `target_repo`, `channel_repos`, and optional drain/epic overrides. Every enabled `--supervisor-config` alert source using `transport = "http"` or `transport = "mcp"` (and every enabled standalone user-scope source started without a repository) SHALL require at least one of `target_repo` or `channel_repos`; repo-scoped local configs MAY omit both to inherit `--repo`. Unknown keys or invalid values SHALL fail load naming the key without echoing endpoints.

#### Scenario: Unknown key inside a named alert source is refused

- **WHEN** a local layer sets an unknown key `servr = "x"` under `[supervisor.alerts.sources.homelab]`
- **THEN** `config.Load` fails naming `supervisor.alerts.sources.homelab.servr`

#### Scenario: Invalid transport or unsafe HTTP endpoint is refused without echoing value

- **WHEN** a local layer sets `transport = "mcp"` without `server`, or `transport = "http"` with `endpoint = "http://user:secret@alerts.example/hook"`, or `provider = "discord"` without `channel_patterns`
- **THEN** `config.Load` fails naming the offending key and never prints `secret`

#### Scenario: Enabled multi-repo MCP alert source without repository routing fails closed

- **WHEN** `--supervisor-config` defines an enabled alert source with `transport = "mcp"` and neither `target_repo` nor `channel_repos`
- **THEN** `lotan-server` startup exits with code `2` naming the source key before starting alert polling
