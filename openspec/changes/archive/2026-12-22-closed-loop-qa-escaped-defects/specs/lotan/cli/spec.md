## ADDED Requirements

### Requirement: Operator defect inspection, ingest, retro, and breaker resume CLI

`lotan` SHALL expose `lotan defect list|show|ingest|retro|resume [--hub-repo R | --local] [--json]` (`lotan.defect.cli/v1`), `lotan supervisor defects [--json]` (`lotan.supervisor.defects/v1`), `defects` in `lotan supervisor plugins --json`, `--caused-by` on `lotan supervisor bead create`, `--dep ID:caused-by` on `lotan supervisor bead update`, and effective `[qa]` rendering in `lotan status`.

#### Scenario: Operator inspects defects and supervisor plugin status in JSON
- **WHEN** an operator runs `lotan defect list --local --json` and `lotan supervisor defects --json`
- **THEN** `lotan` emits valid `lotan.defect.cli/v1` and `lotan.supervisor.defects/v1` documents and exits `0`

#### Scenario: Status prints resolved [qa] lifecycle policy
- **WHEN** `lotan status` runs in a repository with `.agents/lifecycle.toml` declaring `[qa]`
- **THEN** both text and `--json` outputs include the resolved `qa` fields and their layer sources

### Requirement: Host pre-upgrade XDG rollback snapshot and autonomous self-rollback CLI

Before swapping binaries, `lotan update` and `SelfReleaseFlow` SHALL snapshot prior `lotan`/`lotan-server` binaries and reconcile records under `$XDG_STATE_HOME/lotan/rollback/` with SHA-256 manifests. On failed post-update health or soak checks, Lotan SHALL auto-restore, re-reconcile assets, and write a bad-version hold blocking re-upgrade loops. `lotan rollback status|list|apply|clear-hold [--hub-repo R --adapter A | --host] [--json]` SHALL control rollbacks.

#### Scenario: Failed post-update healthcheck auto-restores binary, assets, and pins bad version
- **WHEN** `lotan update` swaps a newer binary whose post-swap healthcheck fails
- **THEN** Lotan verifies and atomically restores the pre-upgrade XDG snapshot, re-reconciles user assets back to the prior version, and writes `hold.json` blocking that broken version from re-installing on subsequent `ReleaseWatch` checks

#### Scenario: Operator clears host rollback hold or triggers target repo rollback
- **WHEN** an operator runs `lotan rollback clear-hold --host --json` or `lotan rollback apply --hub-repo R --adapter prod --json`
- **THEN** host hold removal clears `hold.json` cleanly and repo rollback calls `POST /api/v1/repos/{repoId}/rollback` returning `lotan.rollback/v1`
