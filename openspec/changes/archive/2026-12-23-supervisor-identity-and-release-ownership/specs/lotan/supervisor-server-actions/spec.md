## ADDED Requirements

### Requirement: Every audited action names its actor

Every `hub_action_audit` row SHALL carry a non-empty `actorName`. Actions made with the admin token file SHALL be recorded as `admin-token-file` actions made with the dashboard session as `dashboard`, and actions on a server without authentication as `insecure-no-auth`; token creation SHALL refuse these names. A valid `X-Lotan-Actor` header SHALL be recorded as `detail.declaredActor` and SHALL NOT affect authorization.

#### Scenario: The supervisor and a person are told apart

- **WHEN** a supervisor with the token `sup-arinn-desktop` creates a bead and a person with the admin token `aaron` merges a pull request
- **THEN** the two audit rows carry those names with roles `supervisor` and `admin`

#### Scenario: A supervisor on the admin token file is still visible

- **WHEN** the supervisor runtime acts with the admin token file
- **THEN** the row has `actorName` `admin-token-file` and `detail.declaredActor` `supervisor/<id>`

### Requirement: One recorded release owner per repository

`lotan-server` SHALL keep at most one release owner record per repository, with the supervisor as owner when none exists. Only `RoleAdmin` SHALL take or return ownership. Every change SHALL be audited and SHALL wake the connected supervisor.

#### Scenario: Taking over and returning

- **WHEN** `aaron` takes over the release and later returns it
- **THEN** `GET /api/v1/repos/{repoId}/release-owner` shows `aaron` and then the supervisor, and the supervisor receives a `release-owner-changed` wake each time

#### Scenario: A supervisor token cannot change the owner

- **WHEN** a `RoleSupervisor` token calls `PUT` or `DELETE` on the owner route
- **THEN** the hub answers `403` and audits the refusal as `denied`

### Requirement: Release actions respect the recorded owner

While an admin owns the release, the hub SHALL refuse a `RoleSupervisor` token's release actions with `409 release-owned-by-other`: merge, closeout and update-branch of listed and Release Please pull requests, fix beads for listed epics, and deploys and manual rollbacks of that repository. Hub flows SHALL NOT merge those pull requests. The hub's own rollback of a failed soak SHALL NOT be gated by the owner. An admin who is not the owner SHALL be warned in the reply and the audit row, not refused.

#### Scenario: The supervisor is refused while a person owns the release

- **WHEN** `aaron` owns the release with epic `lotan-lgw5` and the supervisor files a fix bead for that epic
- **THEN** the hub answers `409 release-owned-by-other` naming `aaron`, creates no bead and audits the refusal as `denied`

#### Scenario: A manual rollback is a release action

- **WHEN** `aaron` owns the release and the supervisor calls `POST /api/v1/repos/{repoId}/rollback`
- **THEN** the hub answers `409 release-owned-by-other`, runs no rollback command, sets no holds and audits the refusal as `denied`, while a failed soak is still rolled back by the hub

#### Scenario: A second admin is warned, not refused

- **WHEN** another admin merges a listed pull request while `aaron` owns the release
- **THEN** the merge proceeds under the normal gates, the reply carries `release-owned-by:aaron` and the audit row has `ownerConflict` true
