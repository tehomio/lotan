# lotan/web Specification Delta

## ADDED Requirements

### Requirement: Authenticated Hub gRPC relay for remote-host supervisor actions
`HubService.Connect` SHALL support additive `ClearExhausted`, `DrainAdd`, and `KillPane` commands, and `lotan-server` SHALL expose authenticated HTTP relay routes `POST /api/v1/clients/{clientId}/{clear-exhausted,drain-add,kill-pane}` behind `requireAuth`. Target `lotan loop` clients SHALL enforce local guardrails before mutating state (`DrainAdd` refuses `needs-spec`, `needs-human`, and `never_unattended`; `KillPane` targets only run-owned panes).

#### Scenario: Remote `DrainAdd` refuses `never_unattended` or `needs-human` beads
- **WHEN** an authenticated caller posts `POST /api/v1/clients/{clientId}/drain-add` for a bead labeled `needs-human`
- **THEN** the target client refuses the command with `ERROR_CODE_REFUSED` without modifying the drain list

#### Scenario: Older client returns `ERROR_CODE_UNSUPPORTED` without breaking the hub
- **WHEN** `lotan-server` relays `ClearExhausted` to an older `lotan loop` that does not implement the command
- **THEN** the hub returns a structured unsupported error and the supervisor escalates cleanly instead of crashing

### Requirement: Hub self-release control action and deploy blast-radius approval cards
`POST /api/v1/supervisors/{supervisorId}/control` SHALL accept `action: "self_release"` to trigger Flow #4 explicitly, and `hubui`'s Supervisor screen SHALL render structured `blast_radius.py` summaries on deploy `pending_approvals` cards alongside an explicit self-release trigger control.

#### Scenario: Operator triggers self-release from Hub control API
- **WHEN** an authenticated operator posts `{"action":"self_release"}` to `/api/v1/supervisors/sup-1/control`
- **THEN** `lotan-server` relays the control command over `SupervisorConnect` and returns `204 No Content` once acknowledged
