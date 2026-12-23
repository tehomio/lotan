## ADDED Requirements

### Requirement: The dashboard shows the release owner and the supervisor's credential

The Release Train view SHALL show who owns the release and since when, and SHALL offer take over and return with a confirmation dialog. The supervisor view SHALL show a text warning while a supervisor is connected with an admin token.

#### Scenario: Ownership changes live

- **WHEN** an admin takes over a release from the CLI
- **THEN** the open Release Train view shows the new owner without a reload
