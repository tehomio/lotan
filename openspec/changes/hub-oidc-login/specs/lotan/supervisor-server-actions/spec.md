# lotan/supervisor-server-actions Specification

## MODIFIED Requirements

### Requirement: Every audited action names its actor

Every `hub_action_audit` row SHALL carry a non-empty `actorName`. Actions made with the admin token file SHALL be recorded as `admin-token-file`, actions made with the admin-token dashboard session as `dashboard`, actions made by a person signed in through OpenID Connect as `oidc:<username>`, actions on a server without authentication as `insecure-no-auth`, and rows appended with no caller principal as `unauthenticated` (with an empty role). Hub-initiated work SHALL be recorded under a reserved hub actor name (`lotan-server`, `hubsupervisor`, `hubcloseout`, or `lotan-server:reconcile`), never empty and never `unauthenticated`. `unauthenticated` is itself a reserved name. Token creation and auth-config loading SHALL refuse all reserved names and any name starting with `oidc:`, and SHALL refuse any name containing a control, format, or other invisible character (for example a zero-width space, a bidirectional override, a variation selector, or U+2800 Braille Pattern Blank). Reserved-name matching SHALL apply Unicode NFKC normalisation, remove those invisible characters and all whitespace, and fold case, so look-alikes of a reserved name (such as full-width letters) are refused too. A valid `X-Lotan-Actor` header SHALL be recorded as `detail.declaredActor` and SHALL NOT affect authorization.

#### Scenario: The supervisor and a person are told apart

- **WHEN** a supervisor with the token `sup-arinn-desktop` creates a bead and a person with the admin token `aaron` merges a pull request
- **THEN** the two audit rows carry those names with roles `supervisor` and `admin`

#### Scenario: A supervisor on the admin token file is still visible

- **WHEN** the supervisor runtime acts with the admin token file
- **THEN** the row has `actorName` `admin-token-file` and `detail.declaredActor` `supervisor/<id>`

#### Scenario: Hub-initiated audit rows use a reserved actor name

- **WHEN** the hub initiates a background action such as a post-deploy rollout hold or appends an audit row with no caller principal
- **THEN** the recorded `hub_action_audit` row carries a reserved hub actor name (such as `lotan-server` with role `system`), never an empty string and never `unauthenticated`
- **AND** a row appended with no caller principal and no hub actor carries `actorName` `unauthenticated`

#### Scenario: Reserved and look-alike token names are refused

- **WHEN** `POST /api/v1/tokens` or an auth config names a token `unauthenticated`, `Dashboard`, `dashboard` followed by a zero-width space, `lotan-server` followed by a variation selector, or the full-width `ｄａｓｈｂｏａｒｄ`
- **THEN** the hub refuses the name, and no token is stored
