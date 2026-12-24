# lotan/observability Specification Delta

## MODIFIED Requirements

### Requirement: Host disk gauges and reclaim counters (R5)

When telemetry is enabled, the scheduler SHALL export observable gauges `lotan.host.disk.{available_bytes,total_bytes,free_inodes,total_inodes,hold}` keyed by bounded `lotan.disk.mount` (`repo`|`state`|`cache`|`tmp`) without `lotan.domain`, paths, or session IDs, and SHALL increment `lotan.disk.reclaimed_bytes` and `lotan.disk.reclaim_runs` with closed-set `category`, `tier`, and `outcome` attributes (including `handoff_archive` in the closed `lotan.disk.category` set).

#### Scenario: Host disk gauges omit inode series on zero-inode mounts

- **WHEN** `Live.SetDisk` updates a mount whose `InodesMeasured` is false (`total_inodes == 0`)
- **THEN** `lotan.host.disk.available_bytes` and `lotan.host.disk.total_bytes` are emitted with `lotan.disk.mount` and `lotan.host.disk.free_inodes` and `lotan.host.disk.total_inodes` are omitted

#### Scenario: Reclaim counters record reclaimed bytes and pass outcome

- **WHEN** a soft-tier reclaim pass frees bytes from `artifacts`, `gocache`, and `handoff_archive` without errors
- **THEN** `lotan.disk.reclaimed_bytes` increments per category (`lotan.disk.category` in `worktree|artifacts|gocache|golangci_lint|uv|npm|cargo|archive|handoff_archive|bench|tmp|git_maint|hub_mirror`) with `lotan.disk.tier = "soft"`, and `lotan.disk.reclaim_runs` increments by 1 with `lotan.disk.tier = "soft"` and `lotan.disk.outcome = "ok"`
