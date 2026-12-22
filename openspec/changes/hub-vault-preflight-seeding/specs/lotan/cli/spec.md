## ADDED Requirements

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
