## ADDED Requirements

### Requirement: Read-only Defects, Soak, and Retro repository view in Hub Web UI

The Hub Web UI SHALL add a read-only `Defects` tab (`/repos/:client/defects`) on `RepoPage` subscribed to SSE `defects` (`ChangeDefects`), displaying active deploy soak windows, rollback/breaker states, deduplicated defects with `caused-by` epic provenance, and escape retro/sibling/guardrail reports. It SHALL expose no mutation controls, render explicit standalone/`501`, empty, and retryable error states, and pass Playwright/axe-core WCAG 2.2 AA checks.

#### Scenario: Defects tab updates live on SSE defects events and degrades cleanly on standalone clients
- **WHEN** the Hub UI opens `/repos/:client/defects` for a hub-managed repository and receives a `defects` SSE event
- **THEN** it re-fetches defects and soak state read-only with zero mutation buttons and displays active soaks, circuit-breaker badges, `caused-by` epic attribution, and retro reports
- **AND** on a standalone client or `501` backend it renders an explicit inline state without breaking other tabs
