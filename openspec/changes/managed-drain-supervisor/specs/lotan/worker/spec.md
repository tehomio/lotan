# lotan/worker Specification Delta

## ADDED Requirements

### Requirement: Interactive supervisor pane launch and close on `herdr-core`
`herdrcore.CLI` SHALL provide `LaunchSupervisor(supervisorID, name, argv, cwd)` spawning an interactive background terminal labelled `lotan.supervisor=<id>` and `task=<name>`, `SupervisorLive(paneID)` probing whether a terminal is currently live, and `CloseSupervisor(paneID)` closing terminals carrying a non-empty `lotan.supervisor` label while refusing unlabelled foreign terminals. `ClosePane` SHALL remain restricted to fleet worker terminals carrying both `lotan.fleet` and `lotan.bead`.

#### Scenario: `herdr-core` launches and closes a supervisor terminal without touching foreign terminals
- **WHEN** `LaunchSupervisor("sup-1", "lotan-supervisor", ["pi", "/skill:lotan-supervisor"], "/home/u")` runs
- **THEN** `hc run` creates a terminal labelled `lotan.supervisor=sup-1` and `task=lotan-supervisor`
- **AND** `CloseSupervisor` kills and removes that terminal while refusing any terminal lacking `lotan.supervisor`
- **AND** `ClosePane` continues to refuse terminals that carry `lotan.supervisor` without `lotan.fleet` and `lotan.bead`
