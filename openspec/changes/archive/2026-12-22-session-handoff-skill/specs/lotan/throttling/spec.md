# lotan/throttling Specification Delta

## ADDED Requirements

### Requirement: Automatic TTL pruning of archived session handoffs

`internal/disk` SHALL wire `CategoryHandoffArchive` (`"handoff_archive"`) into `Inspect`, `GC`, and `CheckAndReclaim`. When `handoff_archive_max_days > 0`, `PruneHandoffArchive` SHALL delete only regular `.md` files inside `~/.lotan/handoffs/<project>/archive/` older than the TTL, never touching active unarchived handoffs, non-`.md` files, or symlinks. When `0`, it SHALL report bytes and delete nothing.

#### Scenario: Aged archived handoff is pruned while active handoffs and symlinks remain untouched

- **WHEN** `~/.lotan/handoffs/proj/archive/old.md` (45 days old), `~/.lotan/handoffs/proj/archive/fresh.md` (5 days old), `~/.lotan/handoffs/proj/active-old.md` (60 days old), and a symlink `~/.lotan/handoffs/proj/archive/link.md` exist and `PruneHandoffArchive` runs with `MaxDays = 30` and `DryRun = false`
- **THEN** only `archive/old.md` is removed, `ItemsRemoved == 1`, and `archive/fresh.md`, `active-old.md`, and the symlink target remain untouched

#### Scenario: Dry-run and `MaxDays = 0` leave archived handoffs untouched

- **WHEN** `PruneHandoffArchive` runs with `DryRun = true` (with `MaxDays = 30`), or with `DryRun = false` and `MaxDays = 0`
- **THEN** no files are deleted on disk, dry-run reports the reclaimable count and bytes, and `MaxDays = 0` reports `ItemsRemoved == 0` and `ReclaimedBytes == 0`
