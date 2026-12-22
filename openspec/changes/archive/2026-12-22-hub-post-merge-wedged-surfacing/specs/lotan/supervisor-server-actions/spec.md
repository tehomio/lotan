## ADDED Requirements

### Requirement: Server-hosted `unblock` flow emits `epic-wedged` wakes for Hub-managed and standalone epic drains

`ServerUnblockSource` SHALL measure `hub_drains` per `hub_repo_id` via `drainstatus.Measure` and emit `WedgedEpics` on `ClientID = "hub:" + hub_repo_id` for wedged epics (delivering one deduplicated `epic-wedged` `SupervisorWake` per repo). `liveClient` SHALL also extract `WedgedEpics` from `DrainView.wedged` for standalone (`!dispatched`) Hub clients even with zero `outside` blockers, while ignoring worker (`dispatched`) local drains.

#### Scenario: Wedged Hub-managed epic drain wakes connected supervisors once per repo

- **WHEN** `lotan-server` hosts `[flows.unblock]` for a repository with a Hub-managed epic drain `E` whose only remaining children are blocked / `needs-human` (with zero outside blockers) and multiple workers are attached
- **THEN** `ServerUnblockSource.Clients` emits `WedgedEpics` for `E` under `ClientID = "hub:<hub_repo_id>"` alone, and `lotan-server` delivers one `SupervisorWake` with `flow: "unblock"`, `kind: "epic-wedged"`, `target: "E"`, and `dedup_key: "unblock|epic-wedged|hub:<hub_repo_id>|E"`

#### Scenario: Connected standalone client with wedged drain wakes via `DrainView`

- **WHEN** a standalone (`!dispatched`) Hub client pushes a `BoardView` whose unfinished drain `E` carries `wedged: true` and no outside blockers
- **THEN** `ServerUnblockSource.liveClient` populates `WedgedEpics` for `E` under that client's `ClientID`

### Requirement: Server-hosted `deploy` flow withholds `post-merge` deploy beads until `CloseoutPostMerge`

`ServerDeploySource` (`internal/hubsupervisor/deploy_adapter.go`) SHALL compute `selection.PostMergeSet` for every Hub-managed epic drain in `hub_drains` whose closeout is not in stage `CloseoutPostMerge` and SHALL report `Unblocked: false` for those unfinished deploy beads, preventing `DeployFlow` from publishing pending deploy approval cards or running `DeployRunner` before `epic/<id>` merges and enters `CloseoutPostMerge`.

#### Scenario: Hub `DeployFlow` withholds a `post-merge` deploy child until `CloseoutPostMerge`

- **WHEN** a Hub-managed epic drain `E` has not reached `CloseoutPostMerge` and contains an open `deploy` + `post-merge` child with no explicit `blocks` dependencies
- **THEN** `ServerDeploySource.Deploys` reports `Unblocked: false` and `DeployFlow` creates no pending deploy card and runs no deploy adapter until `E`'s closeout reaches `CloseoutPostMerge`
