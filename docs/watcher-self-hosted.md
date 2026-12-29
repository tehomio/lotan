# Self-Hosted Incident Response Watcher

`lotan watcher` provides a pluggable incident-response watcher that runs in two modes:

1. **Standalone mode (`lotan watcher run`)** — single-process, no `lotan-server` required. Executes built-in (`http`, `promql`, `loki`, `alertmanager`, `k8s`, `discord`, `slack`, `webhook`) and external (`external-http`, `external-exec`, `external-mcp`) plugins directly against a local SQLite database reusing hub migration `v15`.
2. **Hub + Runner mode (`lotan watcher runner`)** — lightweight gRPC data-plane runner (`mode = "watcher-runner"`) connecting to `lotan-server` with a repo-scoped `RoleWorker` token. `lotan-server` stays control-plane-only while runners execute `WatchJob`s with local `secret_ref` resolution.

## Quick Start: Standalone (No Server)

Copy the example config and run a single patrol cycle:

```sh
cp deploy/watcher.example.toml ./watcher.toml
lotan watcher run --config ./watcher.toml --db ./watcher.sqlite --once --json
```

Inspect incidents, checks, and status locally:

```sh
lotan watcher status --local ./watcher.sqlite --json
lotan watcher incidents --local ./watcher.sqlite --active --json
lotan watcher show <incident-id> --local ./watcher.sqlite --json
lotan watcher checks --local ./watcher.sqlite --json
```

### Local Tier 1 Approval Workflow

Tier 1 playbooks default to `require_approval = true`. In standalone mode, pending approvals are stored in `hub_incident_actions` (`status = 'pending_approval'`) without seeding `hub_repos`.

Approve (and execute immediately when `--config` is passed) or reject locally:

```sh
lotan watcher approve <action-or-incident-id> --local ./watcher.sqlite --config ./watcher.toml --json
lotan watcher reject  <action-or-incident-id> --local ./watcher.sqlite --note "investigating manually" --json
```

## Quick Start: Docker Compose

The vendored compose bundle [`deploy/docker-compose.watcher.yml`](../deploy/docker-compose.watcher.yml) runs distroless, non-root (`65532:65532`), read-only containers built from [`cmd/lotan/Dockerfile.watcher-runner`](../cmd/lotan/Dockerfile.watcher-runner).

`Dockerfile.watcher-runner` is a self-contained multi-stage build: it compiles the Lotan harness telemetry bundles, generates the hub protobuf code (`buf`) and embedded `payload.tar.gz` archive (`go generate ./internal/hubpb ./internal/payload`), and builds a static `lotan` binary inside the container. It builds directly from a fresh git checkout with no host `mise run go:generate` pre-step.

To build the image explicitly from the repository root (or pass `--build` to `docker compose ... up -d` after pulling changes):

```sh
docker build -f cmd/lotan/Dockerfile.watcher-runner -t lotan-watcher-runner:local .
```

### Standalone Profile

```sh
docker compose -f deploy/docker-compose.watcher.yml --profile standalone up -d
```

### Hub + Runner Profile

`lotan-server` and `watcher-runner` intentionally use separate configs:
- `lotan-server` mounts [`deploy/supervisor.watcher.example.toml`](../deploy/supervisor.watcher.example.toml) (override via `HUB_SUPERVISOR_CONFIG`) with `[flows.alerts]`, `[watcher]`, and `[notifiers.*]`. Runner-only tables (`[runner]`, `[secrets]`, `[mcp_servers]`) and runner-only plugins (`external-exec`, `external-mcp`) are rejected by `lotan-server` with exit `2`.
- `watcher-runner` mounts [`deploy/watcher.example.toml`](../deploy/watcher.example.toml) (override via `WATCHER_CONFIG_FILE`) with `[runner]`, `[secrets.*]`, `[mcp_servers.*]`, and any `external-exec` / `external-mcp` providers.

Mint a repo-scoped `RoleWorker` token on `lotan-server`, place it in `./secrets/worker-token`, and start both services:

```sh
docker compose -f deploy/docker-compose.watcher.yml --profile hub up -d
```

## Runner-Local `external-mcp` Plugins

Both `lotan watcher run` and `lotan watcher runner` support runner-local stdio MCP servers declared under `[mcp_servers.<name>]` and referenced by `[watcher.providers.<provider>]` (`plugin = "external-mcp"`):

```toml
[mcp_servers.ops_mcp]
command = "/usr/local/bin/ops-mcp-server"
args = ["--stdio"]
env_allow = ["OPS_MCP_PROFILE"]
timeout = "15s"

[watcher.providers.ops_mcp]
plugin = "external-mcp"
server = "ops_mcp"
default_tool = "check_health"
allowed_tools = ["check_health"]
```

- Servers are launched directly via `exec.CommandContext` (zero shell, scrubbed env + explicit `env_allow`, bounded 64 KiB tool output, context timeouts) using JSON-RPC 2.0 (`initialize` -> `notifications/initialized` -> `tools/call`).
- Startup validation fails closed with exit `2` on unknown server names, non-absolute `command` paths, or any `default_tool` / check `tool` outside `allowed_tools`.

## Hub-Connected Runner Daemon

```sh
lotan watcher runner \
  --hub lotan-server:7420 \
  --token-file /var/run/lotan/worker-token \
  --config /etc/lotan/watcher.toml
```

- Authenticates with a repo-scoped `RoleWorker` token (never receives bead leases).
- Automatically reconnects with exponential backoff and heartbeats across hub restarts.
- Resolves `[secrets.<ref>]` locally on every job execution via symlink-friendly file reads (`os.Open`), scrubbing any resolved values from `WatchJobResult` before sending frames back to `lotan-server`.

## CLI Reference (`lotan watcher`)

All subcommands emit versioned `lotan.watcher.*/v1` JSON when `--json` is passed and exit:
- `0` — success
- `1` — runtime or operational failure (unreachable hub, store error, refused action)
- `2` — usage or configuration validation error (fail-closed on unknown TOML keys, cyclic topology, invalid durations/timezones/regexes, conflicting `*_file`/`*_env`)

| Subcommand | JSON Schema | Description |
|---|---|---|
| `lotan watcher run --config <path> [--db <path>] [--once]` | `lotan.watcher.run/v1` | Run standalone patrol loop (or single cycle with `--once`) over local SQLite |
| `lotan watcher runner --hub <url> --token-file <path> --config <path>` | `lotan.watcher.runner/v1` | Run gRPC `watcher-runner` daemon |
| `lotan watcher status [--hub-repo <id> \| --local <db>]` | `lotan.watcher.status/v1` | Summarize active incidents, check health, pending approvals, and runners |
| `lotan watcher incidents [--hub-repo <id> \| --local <db>]` | `lotan.watcher.incidents/v1` | List incidents (`--status`, `--active`, `--roots`, `--service`, `--limit`) |
| `lotan watcher show <incident-id> [--hub-repo <id> \| --local <db>]` | `lotan.watcher.show/v1` | Show incident details, evidence, events, actions, and blast-radius children |
| `lotan watcher checks [--hub-repo <id> \| --local <db>]` | `lotan.watcher.checks/v1` | Show latest patrol check runs (or `--check <name>` history) |
| `lotan watcher runners [--hub <url> \| --local <db>]` | `lotan.watcher.runners/v1` | List connected watcher runners visible to caller's token |
| `lotan watcher trigger <check-name> [--hub-repo <id> \| --local <db> --config <path>]` | `lotan.watcher.trigger/v1` | Trigger one patrol check on demand |
| `lotan watcher approve <id> [--hub-repo <id> \| --local <db>]` | `lotan.watcher.approve/v1` | Approve a pending Tier 1 remediation (hub approval or local action) |
| `lotan watcher reject <id> [--hub-repo <id> \| --local <db>]` | `lotan.watcher.reject/v1` | Reject a pending Tier 1 remediation and escalate to Tier 2 |
