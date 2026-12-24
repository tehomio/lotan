# lotan/web Specification Delta

## ADDED Requirements

### Requirement: Hub UI surfaces and manages repo-level blanket deploy authorization

`GET /api/v1/repos` (`HubRepoInfo.deploy_auth`) and `GET /api/v1/repos/{repoId}/drains` (`HubDrainList.deploy_auth`) SHALL include `HubDeployAuthStatus`, and `/api/v1/events` SHALL emit `event: deploy-auth`. `Overview` and `RepoPage` SHALL display a WCAG 2.2 AA badge with non-color cue, live remaining countdown (or `"No expiry"`), blocked-by-hold callout, and admin grant (presets `1h`/`4h`/`8h`/`24h`, custom, confirmed `"No expiry"`, note) and revoke controls.

#### Scenario: Overview and RepoPage update live on grant, revoke, and deploy_hold toggle

- **WHEN** an operator grants a 4h blanket deploy authorization from `RepoPage` (or via CLI)
- **THEN** SSE `deploy-auth` updates both `RepoPage` and `Overview` without reload, showing the active badge, countdown, and Revoke action; toggling `deploy_hold` switches the indicator to blocked-by-hold immediately
