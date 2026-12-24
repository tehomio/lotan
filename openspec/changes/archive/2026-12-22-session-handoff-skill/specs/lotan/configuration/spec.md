# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: Local-only `[disk] handoff_archive_max_days` retention key

The local-only `[disk]` table SHALL accept `handoff_archive_max_days` (whole days, default `30`; `0` disables pruning; negative refused naming `disk.handoff_archive_max_days`). Setting it in committed `.agents/lotan.toml` SHALL be refused before decode with exit code `2` naming the file, key, and local layer without echoing its value. `lotan config --json` SHALL project `.disk.handoff_archive_max_days`.

#### Scenario: Default and zero values load in local layers

- **WHEN** no layer sets `disk.handoff_archive_max_days`
- **THEN** `config.Load` resolves `disk.handoff_archive_max_days = 30` and `lotan config --json` projects `.disk.handoff_archive_max_days == 30`
- **AND** when a local layer sets `disk.handoff_archive_max_days = 0`, `config.Load` succeeds with automatic handoff archive pruning disabled

#### Scenario: Negative or committed `disk.handoff_archive_max_days` is refused

- **WHEN** a local layer sets `disk.handoff_archive_max_days = -1`, or committed `.agents/lotan.toml` sets `disk.handoff_archive_max_days = 7`
- **THEN** `config.Load` fails with exit code `2` naming `disk.handoff_archive_max_days` (and for committed `.agents/lotan.toml`, naming the local layer without echoing the value)
