# lotan/web Specification Delta

## ADDED Requirements

### Requirement: Hub `RepoState` and SSE stream propagate `supervisor_skill_fingerprint`
`lotan.hub.v1.RepoState` SHALL carry an additive `string supervisor_skill_fingerprint = 4` field without raising `hubversion.Min()`. `hubclient.StateSource.Compose` SHALL populate `supervisor_skill_fingerprint` from `prompts.Resolve(cfg).SupervisorSkill`, so any change to the supervisor skill surface triggers a client state push and an immediate Hub SSE `event: state` (`GET /api/v1/events`) carrying `supervisorSkillFingerprint` to connected supervisors.

#### Scenario: Supervisor skill edit triggers a Hub SSE `state` event
- **WHEN** a connected repository's `.lotan/skills/lotan-supervisor-alerts.md` changes while the board is otherwise unchanged
- **THEN** `StateSource.Compose` returns a new `supervisor_skill_fingerprint`, `hubclient` treats the state as changed and pushes it to `lotan-server`, and subscribers on `GET /api/v1/events` receive an `event: state` carrying the updated `supervisorSkillFingerprint`
