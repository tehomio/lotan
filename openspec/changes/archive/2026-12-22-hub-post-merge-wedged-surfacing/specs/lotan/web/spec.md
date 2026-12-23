## MODIFIED Requirements

### Requirement: Mode and drain progress

The console and Hub dashboard SHALL show the admission mode and each drain entry's progress and active `closeout` status from `drainstatus.Measure`. `lotan.hub.v1.DrainView` SHALL use only 32-bit integers, booleans, and strings, adding `post_merge = 21`, `wedged = 22`, and `wedged_reason = 23` without bumping `hubversion.Min()`, and `webview.DrainView` SHALL serialize them directly. Active closeouts (including `post-merge`) SHALL keep `done: false` and remain counted in `active drains`.

#### Scenario: Drain mode

- **WHEN** two drain entries are active
- **THEN** `/api/board` carries the admission mode `drains` and two `drains` entries in rank order, each with its id, kind, rank, ceiling and the progress counts `lotan drain status` reports for it

#### Scenario: Drain mode with active closeout

- **WHEN** epic drain E has all children closed and is in closeout stage `awaiting-release` (or `release-failed`)
- **THEN** `/api/board` and Hub `BoardView` emit E with `done: false` and `closeout` populated, `ClosedDrains` renders the closeout stage and links without the `done` class, and `Overview` counts E in `active drains`

#### Scenario: Hub drain progress carries `post_merge`, `wedged`, and `wedged_reason`

- **WHEN** a Hub-managed or standalone epic drain E has unfinished `post-merge` children or is wedged with zero workable and zero `in_progress` work
- **THEN** `GET /api/v1/repos/{repoId}/drains` (`progress`), `GET /api/v1/clients/{clientId}/state` (`board.drains`), `SupervisorStatusSnapshot.instances`, and SSE `event: state` carry `postMerge`, `wedged`, and `wedgedReason`, and during `closeout.stage == "post-merge"` E stays `done: false` and active across the dashboard (while older clients omitting fields 21–23 decode cleanly as empty/false)

#### Scenario: Domain mode

- **WHEN** no drain entry is active
- **THEN** `/api/board` carries the admission mode `drains` (never `domain`) and an empty `drains` list, and shows no backlog counts

## ADDED Requirements

### Requirement: Hub Web UI surfaces wedged drains, post-merge beads, and `post-merge` closeout

`internal/hubui/web/` SHALL type optional `postMerge`, `wedged`, and `wedgedReason` on `DrainView` and surface them across `SharedDrainRow`, `DrainItem`, and `CompactDrainRow` (`post-merge` `"accent"`, `awaiting-release-pr` `"warn"`, `wedged` `"danger"` with visible reason), mark `RepoPage`'s `Closed & drains` tab badge `hot` on `wedged` or `release-failed` drains without changing `Overview` `KpiStrip`, and pass `mise run hubui:verify` (WCAG 2.2 AA).

#### Scenario: Shared and standalone drain rows display wedged reason and post-merge phase

- **WHEN** a shared Hub drain or standalone drain has `wedged: true`, `wedgedReason`, and `postMerge` beads (or `closeout.stage == "post-merge"` with an integration PR link)
- **THEN** `SharedDrainRow` renders the `wedged` danger indicator with `wedgedReason`, `postMerge` / `blocked` / `needs-human` IDs, and closeout links; `DrainItem` renders `postMerge` IDs and `wedged` with `wedgedReason`; `CompactDrainRow` renders a concise `wedged` indicator (with accessible reason) and post-merge count across worker, standalone, and snapshot drains; and `RepoPage` marks the `Closed & drains` tab badge hot with zero WCAG 2.2 AA violations
