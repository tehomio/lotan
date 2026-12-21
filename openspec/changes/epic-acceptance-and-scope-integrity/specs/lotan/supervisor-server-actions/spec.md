## ADDED Requirements

### Requirement: Server-enforced epic acceptance merge gate on pull-request merge and closeout

`lotan-server` (`POST /api/v1/repos/{repoId}/prs/{number}/merge`, `hubcloseout.CheckMerge`, and server-hosted `CloseoutFlow`) SHALL refuse to merge any `epic/<id>` integration pull request whose epic carries `openspec_change` and resolves `[acceptance] mode == "required"` unless the epic bead's `metadata.acceptance_json` records a `passed` verdict or `RoleAdmin` waiver matching the exact `headSha` of the pull request. Refusals SHALL occur before any forge merge call, answer HTTP `409 Conflict` with error code `"acceptance-blocked"` and a stable reason (`acceptance_missing`, `acceptance_running`, `acceptance_remediating`, `acceptance_stale`, or `acceptance_escalated`), and record a `denied` row in `hub_action_audit`.

#### Scenario: Epic PR merge without `head_sha` acceptance pass or waiver is refused `409`

- **WHEN** an authorized caller posts `POST /api/v1/repos/{repoId}/prs/{number}/merge` for an `epic/<id>` PR whose epic has `openspec_change` and no `acceptance_json` pass or waiver for `headSha`
- **THEN** `lotan-server` refuses the merge with HTTP `409` (`error: "acceptance-blocked"`), executes zero forge merge calls, and writes a `denied` `pr.merge` entry to `hub_action_audit`

### Requirement: `RoleAdmin`-only audited epic acceptance waiver endpoint

`lotan-server` SHALL expose `POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive` accepting `{"headSha": "<40-hex>", "reason": "<non-empty>"}` (disallowing unknown fields). The route SHALL be restricted exclusively to `RoleAdmin` tokens; `RoleSupervisor` and `RoleWorker` tokens SHALL be refused with HTTP `403` and a `denied` audit row. On success, `lotan-server` SHALL merge the `head_sha`-pinned waiver into the epic bead's `metadata.acceptance_json` in Dolt without clobbering sibling keys, append an `ok` `epic.acceptance.waive` row in `hub_action_audit`, and return HTTP `200` with the updated acceptance state.

#### Scenario: `RoleSupervisor` is denied waiver while `RoleAdmin` waives exact `head_sha`

- **WHEN** a `RoleSupervisor` token posts `POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive`
- **THEN** `lotan-server` refuses with HTTP `403` and records a `denied` audit entry
- **AND** when a `RoleAdmin` token posts a valid `headSha` and `reason`, `lotan-server` persists the waiver in `metadata.acceptance_json`, records an `ok` `epic.acceptance.waive` audit row, and a subsequent `POST /api/v1/repos/{repoId}/prs/{number}/merge` at that exact `headSha` passes the acceptance gate
