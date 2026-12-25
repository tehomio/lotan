## ADDED Requirements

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
