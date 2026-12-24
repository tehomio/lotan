## ADDED Requirements

### Requirement: Read-only Velocity tab on Hub Web UI RepoPage

The Hub Web UI SHALL provide a read-only `Velocity` tab on `RepoPage` (`/repos/:client/velocity`) querying `GET /api/v1/repos/{repoId}/devops/{summary,series,regressions}` and refreshing on SSE `devops` events. It SHALL expose no mutation controls, handle `501`/empty/error states inline, render SLO KPIs, an accessible SVG trend chart with SLO overlay, change-point markers, and tabular fallback, plus Regressions and Flakes tables, passing WCAG 2.2 AA via `mise run hubui:verify`.

#### Scenario: Velocity tab renders trends and handles `501` unsupported cleanly

- **WHEN** an operator opens `/repos/:client/velocity` on a hub whose DevOps store is enabled
- **THEN** the tab displays SLO compliance, CI execution vs. queue latency trends with change-point markers, confirmed regressions, and top flaky tests across dark/light themes and desktop/mobile viewports with zero WCAG 2.2 AA or console violations
- **AND** when the hub returns HTTP `501` (`unsupported`), the tab renders an inline informational state while all other repository tabs continue working
