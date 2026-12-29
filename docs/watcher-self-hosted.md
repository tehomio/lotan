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

The vendored compose bundle [`deploy/docker-compose.watcher.yml`](../deploy/docker-compose.watcher.yml) runs distroless, non-root (`65532:65532`), read-only containers built directly from a clean git checkout with no host `mise run go:generate` pre-step:

- `watcher-standalone` and `watcher-runner` build [`cmd/lotan/Dockerfile.watcher-runner`](../cmd/lotan/Dockerfile.watcher-runner) as `lotan-watcher-runner:local` (override via `LOTAN_WATCHER_IMAGE`).
- `lotan-server` builds [`cmd/lotan-server/Dockerfile.local`](../cmd/lotan-server/Dockerfile.local) as `lotan-server:local` (override via `LOTAN_SERVER_IMAGE`, for example to point at a prebuilt registry image built from [`cmd/lotan-server/Dockerfile`](../cmd/lotan-server/Dockerfile)). `Dockerfile.local` embeds the hub UI, harness telemetry bundles, hub protobufs, and `payload.tar.gz`; both `Dockerfile.local` and the release `cmd/lotan-server/Dockerfile` pre-create `/var/lib/lotan-server` owned by `65532:65532` so Docker seeds the `lotan-server-data` named volume with non-root ownership.

To build the images explicitly from the repository root (or pass `--build` to `docker compose ... up -d` after pulling changes):

```sh
docker build -f cmd/lotan/Dockerfile.watcher-runner -t lotan-watcher-runner:local .
docker build -f cmd/lotan-server/Dockerfile.local -t lotan-server:local .
```

### Standalone Profile

```sh
docker compose -f deploy/docker-compose.watcher.yml --profile standalone up -d --build
```

### Hub + Runner Profile

`lotan-server` and `watcher-runner` intentionally use separate configs:
- `lotan-server` mounts [`deploy/supervisor.watcher.example.toml`](../deploy/supervisor.watcher.example.toml) (override via `HUB_SUPERVISOR_CONFIG`) with `[flows.alerts]`, `[watcher]`, and `[notifiers.*]`. Runner-only tables (`[runner]`, `[secrets]`, `[mcp_servers]`) and runner-only plugins (`external-exec`, `external-mcp`) are rejected by `lotan-server` with exit `2`. State (`hub.sqlite`, `server.token`, and `workspaces/`) is stored on the `lotan-server-data` volume mounted at `/var/lib/lotan-server`.
- `watcher-runner` mounts [`deploy/watcher.example.toml`](../deploy/watcher.example.toml) (override via `WATCHER_CONFIG_FILE`) with `[runner]`, `[secrets.*]`, `[mcp_servers.*]`, and any `external-exec` / `external-mcp` providers.

1. Start `lotan-server` and wait for `/healthz` to return `ok`:

```sh
mkdir -p deploy/secrets
docker compose -f deploy/docker-compose.watcher.yml --profile hub up -d --build lotan-server
curl -sf http://127.0.0.1:7420/healthz
```

2. Mint a repo-scoped `RoleWorker` token against the hub SQLite store (`lotan-server token mint` prints the raw bearer token once on stdout; `--repos` accepts a comma-separated `owner/repo` list or `*`), creating the file under `umask 077` and then handing read-only ownership to UID `65532` (the `watcher-runner` container user):

```sh
(
  umask 077
  docker compose -f deploy/docker-compose.watcher.yml --profile hub exec -T lotan-server \
    /lotan-server token mint \
    --name watcher-runner-lan \
    --repos org/homelab \
    --role worker \
    --db-dsn /var/lib/lotan-server/hub.sqlite > deploy/secrets/worker-token
)
sudo chown 65532:65532 deploy/secrets/worker-token && sudo chmod 0400 deploy/secrets/worker-token
```

If you store the token elsewhere via `WATCHER_RUNNER_TOKEN_FILE`, apply the same `65532:65532` ownership and `0400` permissions so only UID `65532` can read it.

3. Start the full `hub` profile (bringing up `watcher-runner` alongside `lotan-server`):

```sh
docker compose -f deploy/docker-compose.watcher.yml --profile hub up -d
```

To run a prebuilt hub image instead of building locally, set `LOTAN_SERVER_IMAGE` (and optionally `LOTAN_WATCHER_IMAGE`). With `--no-build`, Compose pulls `LOTAN_SERVER_IMAGE` if it is not cached locally and expects the `watcher-runner` image to already exist (either built locally via `docker build -f cmd/lotan/Dockerfile.watcher-runner -t lotan-watcher-runner:local .` or supplied via a prebuilt `LOTAN_WATCHER_IMAGE`):

```sh
LOTAN_SERVER_IMAGE=registry.infra.internal.tehom.io/lotan-server:1.2.3 \
  docker compose -f deploy/docker-compose.watcher.yml --profile hub pull lotan-server
LOTAN_SERVER_IMAGE=registry.infra.internal.tehom.io/lotan-server:1.2.3 \
  docker compose -f deploy/docker-compose.watcher.yml --profile hub up -d --no-build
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
