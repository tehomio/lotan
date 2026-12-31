# lotan/supervisor-server-actions/auth-and-relay Specification

## Purpose
Dedicated supervisor authentication, scoped discovery, actor attribution, approvals, holds, blanket deploy authorization, remote relays, budgets, draft-PR readiness, and ephemeral forge/git auth in `lotan-server`.

## Requirements
### Requirement: Dedicated `RoleSupervisor` authentication and durable action audit

`lotan-server` SHALL support a `supervisor` token role (`RoleSupervisor`),
distinct from `admin` and `worker`. Every mutating supervisor or server action
SHALL record an immutable audit entry in `hub_action_audit` containing timestamp,
actor role/name/token ID, repository, action, target, outcome (`ok`, `denied`,
`failed`), and reason.

#### Scenario: Supervisor token accesses allowed action but is denied admin-only routes

- **WHEN** a caller presents a `RoleSupervisor` token scoped to `org/repo`
- **THEN** `SupervisorConnect` and repo-scoped supervisor action endpoints for `org/repo` succeed
- **AND** requests to `/api/v1/tokens*`, another repository, or `POST /api/v1/repos/{repoId}/release-train/open` fail with HTTP `403` and emit a `denied` audit row

#### Scenario: Worker token cannot invoke supervisor actions

- **WHEN** a caller presents a `RoleWorker` token to any `/api/v1/supervisors/*`, `/api/v1/approvals*`, `/api/v1/audit`, or `/api/v1/repos/*/beads` endpoint
- **THEN** `lotan-server` refuses the request with HTTP `403`

### Requirement: Server-enforced approvals, holds, and untrusted-repo isolation

`lotan-server` SHALL persist pending and resolved approvals in `hub_approvals`
and enforce approval requirements, `deploy_hold`, and `release_hold` server-side.
`lotan-server` MUST NOT execute scripts, git hooks, or deploy commands originating
from a repository checkout or PR branch; OpenSpec archiving and blast-radius
evaluation SHALL execute Go-native, and deploy adapters SHALL load exclusively
from trusted server configuration.

#### Scenario: Unapproved or held deploy is refused server-side

- **WHEN** `POST /api/v1/repos/{repoId}/deploy` is called while `deploy_hold` is active or without an `approved` record in `hub_approvals` for an approval-required adapter
- **THEN** `lotan-server` refuses execution with HTTP `409`, runs no adapter command, and records a `denied` audit entry

#### Scenario: Server archive ignores repository git hooks and branch scripts

- **WHEN** `lotan-server` archives an OpenSpec change during closeout
- **THEN** it executes Go-native archive logic with `core.hooksPath=/dev/null` and never executes `.lotan/scripts/openspec_archive.py` from the branch

### Requirement: Host-targeted dispatch and atomic create-target-drain

`hubdispatch` SHALL support explicit `host:<hostname>` bead labels alongside
`worker-tag:<tag>`, matching connected workers case-insensitively by registered
hostname. `POST /api/v1/repos/{repoId}/beads` SHALL atomically create the bead
in Dolt SQL with requested targeting labels and dependencies, optionally admit
it to `hub_drains`, and wake the dispatcher.

#### Scenario: Bead targeted to a specific host routes only to that host

- **WHEN** a bead is created via `POST /api/v1/repos/{repoId}/beads` with `target_host: "worker-a"` and `drain: true`
- **THEN** the bead is committed in Dolt with label `host:worker-a`, added to `hub_drains`, and dispatched exclusively to a worker registered with host `worker-a`

### Requirement: Remote `ResetBranch` relay with server-side reset counters

`HubService.Connect` SHALL support an additive `ResetBranch` request/reply pair.
`lotan-server` SHALL enforce per-branch reset caps persisted in
`hub_reset_counters` and escalate to the supervisor when the cap is exhausted.

#### Scenario: Branch reset succeeds once and escalates on cap exhaustion

- **WHEN** `unblock` or `POST /api/v1/clients/{clientId}/reset-branch` resets a wedged branch within its cap
- **THEN** the worker resets the branch and returns `reset: true` with the new `head_sha`, and `hub_reset_counters` increments
- **AND** a subsequent reset attempt exceeding the cap is refused without relaying to the worker

### Requirement: Thin laptop supervisor cutover and server-backed CLI

When configured against `lotan-server`, `lotan supervisor run` SHALL operate as
a thin LLM brain and UI/attach shell without running local deterministic flow
loops (other than optional per-worker `host_hygiene`) and without requiring local
git checkouts, `bd`, `gh`, `vault`, or SSH. All supervisor operational actions
SHALL be exposed as server-backed `lotan supervisor` CLI subcommands.

#### Scenario: Thin supervisor operates without local tools or checkouts

- **WHEN** `lotan supervisor run` starts on a host with no local git repo, `bd`, `gh`, or `~/.vault-token`
- **THEN** it connects to `lotan-server` via `SupervisorConnect`, receives `SupervisorWake` exceptions from server-hosted flows, and executes actions via server-backed `lotan supervisor ...` CLI subcommands

### Requirement: Pure-Go GitHub REST client and explicit forge activation in `lotan-server`

`lotan-server` SHALL serve pull-request and release-train API calls via a pure-Go GitHub REST client keyed by `owner/repo` without executing `gh` or cloning bare git mirrors. Forge credentials SHALL activate only via explicit `[forge]` config or `--forge-*` flags (GitHub App, `token_file`, or `token_env`). Invalid or conflicting config SHALL exit `2`; absent config SHALL answer `503`.

#### Scenario: GitHub App mode mints and caches a repo-scoped installation token without cloning mirrors

- **WHEN** `lotan-server serve` is configured with `[forge]` GitHub App credentials and a `repositories` allowlist and receives `GET /api/v1/repos/{repoId}/prs`
- **THEN** it reads `private_key_file` via symlink-friendly open, mints an installation token scoped to the normalized bare repository names, caches it until five minutes before expiry, and answers `200` without invoking `gh` or creating a bare mirror in `--workspace-dir`

#### Scenario: Absent forge configuration keeps PR and closeout routes disabled

- **WHEN** `lotan-server serve` starts without `[forge]` or `--forge-*` flags (even with `--supervisor-config` enabling `[vault]` or `[deploy]`)
- **THEN** `GET /api/v1/repos/{repoId}/prs`, `POST /api/v1/repos/{repoId}/prs/{number}/merge`, and `POST /api/v1/repos/{repoId}/prs/{number}/closeout` respond `503 unavailable`

#### Scenario: Conflicting or malformed forge configuration fails closed at startup

- **WHEN** `lotan-server serve` is given both `[forge]` in `--supervisor-config` and `--forge-token-file` (or mixes `app_id` with `token_file`)
- **THEN** `lotan-server` refuses to start and exits with code `2`

### Requirement: Mirror HTTPS remote normalization and shell-free ephemeral git auth

`hubcloseout.Mirrors` SHALL normalize SSH and empty `git_remote_url` values to `https://<host>/<owner>/<repo>.git` using the repository's `owner/repo` and forge host. When forge auth is active, git commands SHALL receive origin-scoped Basic auth solely via `GIT_CONFIG_*` environment variables, with no shell, no `.git/config` credential writes, and all secrets scrubbed from errors and logs.

#### Scenario: SSH remote normalizes to HTTPS and authenticates without a shell or config write

- **WHEN** a repository registered with an SSH `git_remote_url` is fetched or pushed through `Mirrors` with an active forge token source
- **THEN** git targets the normalized HTTPS URL with `http.<origin>.extraHeader` passed only via `GIT_CONFIG_*` environment variables, `.git/config` contains no token, and any failing git error redacts the token and base64 credential

### Requirement: Scoped `RoleSupervisor` discovery and read-only bead inspection

`lotan-server` SHALL admit repo-scoped `RoleSupervisor` tokens on `GET /api/v1/repos` and `GET /api/v1/clients`, filtering results strictly to allowed repositories. `lotan-server` SHALL expose repo-scoped `GET /api/v1/repos/{repoId}/beads` (filtered listing excluding ephemeral wisps) and `GET /api/v1/repos/{repoId}/beads/{beadId}` (full record, dependencies, metadata, and ordered Dolt `comments` with secret redaction).

#### Scenario: Repo-scoped supervisor discovers only its allowed repository and clients

- **WHEN** a `RoleSupervisor` token scoped to `org/repo-a` calls `GET /api/v1/repos` and `GET /api/v1/clients`
- **THEN** `lotan-server` returns HTTP `200` listing only `org/repo-a` and its connected clients, omitting `org/repo-b`

#### Scenario: Bead detail returns ordered comments and scrubs secret-shaped tokens

- **WHEN** an authorized supervisor calls `GET /api/v1/repos/{repoId}/beads/{beadId}` for a bead whose comments contain a secret-shaped token
- **THEN** `lotan-server` returns the bead record, dependencies, metadata, and comments in `(created_at, id)` order with the secret-shaped value redacted

### Requirement: The supervisor's own token answers every read its skills name

Every hub read verb that the shipped `lotan-supervisor*` skills name SHALL work with the supervisor's own `RoleSupervisor` token, without the admin token. For a repo-scoped token, `lotan-server` SHALL answer `GET /api/v1/leases`, `GET /api/v1/approvals` and `GET /api/v1/audit` without `hub_repo_id` for every repository the token covers, filtering the rows on the server (audit rows without a repository stay visible to all-repo tokens only); a named `hub_repo_id` outside the scope SHALL still be refused with HTTP `403`. `GET /api/v1/supervisors` SHALL admit a supervisor token and list only the supervisors whose credential scope the token covers, so same-host supervisor discovery never asks a route its token cannot use; a discovery caller whose token the hub refuses the list (HTTP `403`) SHALL NOT ask again with that token in the same process. Inside the supervisor runtime, a read (`GET`) the hub refuses with HTTP `403` SHALL be recorded as one open escalation of kind `hub-read-denied` per route and repository (the route as target, with item ids collapsed and a named `hub_repo_id` kept, and the repository it names), which a repeat merges into, and the command SHALL name that escalation on stderr.

#### Scenario: A repo-scoped supervisor token reads every covered repository and nothing else

- **WHEN** a `RoleSupervisor` token scoped to `org/app` runs `lotan supervisor repos`, `fleet`, `drains`, `leases`, `audit`, `bead list`, `bead show`, `release-train status`, `run pane`, `run logs`, `status`, `lotan release owner`, `lotan devops status` and `lotan devops report` inside the supervisor runtime, with leases and audit rows in `org/app` and `org/other`
- **THEN** no read is refused, `leases` and `audit` without `--hub-repo` list `org/app` rows only, and `org/other`'s lease and audit rows and the global audit rows stay invisible

#### Scenario: A denied read is a finding, not a silent retry

- **WHEN** that supervisor runs `lotan supervisor bead list --hub-repo org/other` twice inside the supervisor runtime
- **THEN** both fail with HTTP `403`, the first records one `hub-read-denied` escalation for the route and the repository `org/other`, the second merges into it, and `lotan supervisor escalation list` shows exactly one such record

### Requirement: Bounded worker pane-tail and run-events telemetry relay

`lotan-server` SHALL expose repo-scoped `GET /api/v1/clients/{clientId}/runs/{runId}/pane-tail` and `GET /api/v1/clients/{clientId}/runs/{runId}/events`, relayed over `HubService.Connect` (`PaneTail` / `RunEvents`) with size caps (`32 KiB` pane / `64 KiB` events) and terminal/secret scrubbing. Older workers returning `ERROR_CODE_UNSUPPORTED` SHALL map to HTTP `501`.

#### Scenario: Worker telemetry relay returns scrubbed pane tail and degrades cleanly on older workers

- **WHEN** an authorized supervisor calls `GET /api/v1/clients/{clientId}/runs/{runId}/pane-tail` against a worker supporting `PaneTail`
- **THEN** `lotan-server` relays `Request_PaneTail` and returns HTTP `200` with terminal-scrubbed, secret-redacted text bounded to 32 KiB
- **AND** against an older worker lacking the handler, `lotan-server` responds HTTP `501`

### Requirement: Rolling 24h supervisor budgets and audited remediation verbs

`lotan-server` SHALL persist rolling 24h supervisor action records in `hub_supervisor_budgets` (SQLite and Postgres) and enforce configurable caps (`fix_bead` `3`, `clear_exhausted` `1` shared with `UnblockFlow`, `kill_pane` `1`, `lease_abort` `1`). Exceeding a cap SHALL return `409 budget-exceeded`; only `RoleAdmin` may pass `override: true` (`RoleSupervisor` receives `403`). Every mutation SHALL record a secret-scrubbed `hub_action_audit` row.

#### Scenario: Rolling 24h budget cap is shared across LLM and `UnblockFlow` and only `RoleAdmin` can override

- **WHEN** `UnblockFlow` or a supervisor spends the 1-per-24h `clear-exhausted` cap for a run and the supervisor retries `POST /api/v1/clients/{clientId}/clear-exhausted`
- **THEN** `lotan-server` refuses with HTTP `409 budget-exceeded`
- **AND** a `RoleSupervisor` sending `override: true` fails with HTTP `403`, while a `RoleAdmin` sending `override: true` succeeds

### Requirement: Open fix-bead deduplication and server-side drain guardrails

`POST /api/v1/repos/{repoId}/beads` SHALL accept `dedupKey` and `fixesBead`, refusing duplicate unfinished fix beads with HTTP `409 duplicate-fix-bead` carrying `existingBeadId`, and SHALL permit `drain: true` on `bug` fix beads unless carrying `needs-human`, `needs-spec`, or `never_unattended` guardrails (`409 guardrail-blocked`). `POST /api/v1/repos/{repoId}/drains` SHALL likewise refuse guarded beads with HTTP `409 guardrail-blocked` and audit every outcome. A guardrail label SHALL NOT be removed by a plain bead write: `PATCH /api/v1/repos/{repoId}/beads/{beadId}` (the only supervisor route that removes labels) SHALL refuse a caller other than `RoleAdmin` whose `removeLabels` names `needs-human`, `needs-spec` or a server or repository `never_unattended` token, in every form the label guardrail matches (`needs-human:<x>`, `<dimension>:<token>`), or the `deploy` label that gates the unblock route, in every form the deploy-bead matcher recognises (any case, `deploy:<x>`, `<dimension>:deploy`), with HTTP `409 guardrail-label`, applying none of the request's edits and recording a `denied` `bead.update` audit row. A parked bead is unparked through the governed `POST /api/v1/repos/{repoId}/beads/{beadId}/unblock` with a person's approval: a card the deploy flow settled under a blanket deploy grant (decided by `hubsupervisor` with the blanket approval note) SHALL NOT admit an unblock, whether named by `approvalId` or found by the bead, and is answered HTTP `409 approval-required`. Any other guardrail label is a person's to remove. A bead labelled `security-secret-leak` SHALL be gated the same way for a caller other than `RoleAdmin`: its unblock needs a card a person approved for that bead (`409 approval-required` otherwise, never a card settled under a blanket deploy grant), and `removeLabels` naming `security-secret-leak` answers HTTP `409 guardrail-label`. Adding a guardrail label and removing any other label stay allowed.

#### Scenario: Duplicate open fix bead returns `409` with existing bead ID

- **WHEN** a supervisor calls `POST /api/v1/repos/{repoId}/beads` with `dedupKey: "fix-for:tevel-1:rffmpeg-argv"` while an open bead with label `dedup:fix-for:tevel-1:rffmpeg-argv` already exists
- **THEN** `lotan-server` creates no new bead, records a `denied` audit row, and returns HTTP `409` with `error: "duplicate-fix-bead"` and `existingBeadId` naming the open bead

#### Scenario: Guarded bead cannot be admitted to a drain or auto-drained

- **WHEN** a supervisor calls `POST /api/v1/repos/{repoId}/drains` for a bead labelled `needs-human` (or calls `POST /api/v1/repos/{repoId}/beads` with `drain: true` and a `never_unattended` label)
- **THEN** `lotan-server` refuses with HTTP `409 guardrail-blocked` and records a `denied` audit row

#### Scenario: A supervisor cannot strip a guardrail label with a bead update

- **WHEN** a supervisor calls `PATCH /api/v1/repos/{repoId}/beads/{beadId}` with `removeLabels` naming `needs-human`, `needs-spec:<x>` or a label carrying a server or repository `never_unattended` token
- **THEN** `lotan-server` answers HTTP `409 guardrail-label`, leaves every label on the bead, and records a `denied` `bead.update` audit row
- **AND** the same supervisor may add `needs-human:<x>` and remove a label that is no guardrail, and an admin may remove `needs-human`

#### Scenario: A supervisor cannot drop the deploy gate or reuse a blanket-settled card to unblock

- **WHEN** a supervisor calls `PATCH /api/v1/repos/{repoId}/beads/{beadId}` with `removeLabels` naming `deploy`, `Deploy`, `deploy:<x>` or `<dimension>:deploy` on a parked deploy bead
- **THEN** `lotan-server` answers HTTP `409 guardrail-label`, leaves every label on the bead, and records a `denied` `bead.update` audit row, so the bead's unblock stays gated
- **AND** when the bead's only approved card was settled under a blanket deploy grant, `POST /api/v1/repos/{repoId}/beads/{beadId}/unblock` (with or without that card's `approvalId`) answers HTTP `409 approval-required` and the bead keeps `needs-human`

### Requirement: Immediate worker question push and two-phase `triaging` lifecycle

When a worker `RepoState` adds a new unanswered `lotan ask` question, `lotan-server` SHALL asynchronously push a `SupervisorWake` (`flow: "question"`, `kind: "worker-question"`, `severity: "actionable"`) over `SupervisorConnect`. Judgeable server wakes SHALL seed a `"triaging"` escalation (hidden from `open_escalations`) with a delivery-anchored `240s` fail-open SLA, `10m` queue backstop, and 1x `+180s` extension. Question triage SHALL run even when `PromptLauncher == nil`.

#### Scenario: Judgeable wake stays hidden in `triaging` during LLM verification and fails open on timeout

- **WHEN** a thin supervisor receives a `non-transient-exhaustion` wake while its LLM driver is healthy
- **THEN** it seeds a `"triaging"` escalation (keeping `open_escalations` unchanged and incrementing `triaging_escalations`), stamps the delivery-anchored 240s deadline on prompt delivery, allows at most one `+180s` extension, and automatically promotes the record to `"needs_decision"` if the deadline expires unresolved

#### Scenario: Headless supervisor triages a Hub-pushed `lotan ask` question without a local multiplexer

- **WHEN** a worker posts a new `lotan ask` question and the connected thin supervisor runs with `PromptLauncher == nil`
- **THEN** `lotan-server` immediately pushes a `worker-question` wake over `SupervisorConnect`, the supervisor triages it within the delivery-anchored SLA, and on explicit escalation or timeout records a `"needs_decision"` escalation that auto-resolves once the question is answered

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

### Requirement: Hub blanket deploy authorization persistence, RBAC API, and live worker push

`lotan-server` SHALL persist one repo-level grant in `hub_deploy_auth` (migration v12; the migration runner applies each version by its own `schema_migrations` row, so it neither needs nor assumes v11) and serve `/api/v1/repos/{repoId}/deploy-auth`: `GET` returns live status joined with `deploy_hold` for `RoleAdmin`, repo-scoped `RoleSupervisor`, and repo-scoped `RoleWorker`; `PUT` (validated TTL or `no_expiry`) and `DELETE` SHALL be `RoleAdmin`-only, write `hub_action_audit`, emit SSE `deploy-auth`, and push `DeployAuthState` over gRPC `Connect` (also on `deploy_hold` and `release_hold` changes, including a release run's own freeze and its lift). The evaluated `effective` SHALL be true only for an active grant while `deploy_hold` and `release_hold` are both false and no admin holds the repository's release ownership; a release-owner record that cannot be read counts as held (fail closed). Taking (`PUT`) or returning (`DELETE`) release ownership on `/api/v1/repos/{repoId}/release-owner` SHALL also push the repository's `DeployAuthState` to its connected workers.

#### Scenario: Supervisor and worker tokens are refused on PUT and DELETE

- **WHEN** a `RoleSupervisor` or `RoleWorker` token calls `PUT` or `DELETE /api/v1/repos/{repoId}/deploy-auth`
- **THEN** the hub responds `403 Forbidden`, makes no DB write, and records a denied entry in `hub_action_audit` for `RoleSupervisor`

#### Scenario: Scoped worker token can read its own repo's deploy-auth but not another repo's

- **WHEN** a `RoleWorker` token scoped to `["org/a"]` calls `GET /api/v1/repos/org%2Fa/deploy-auth` vs `GET /api/v1/repos/org%2Fb/deploy-auth`
- **THEN** `org/a` returns `200 OK` with `HubDeployAuthStatus` and `org/b` returns `403 Forbidden`

#### Scenario: An admin's release ownership makes an active grant ineffective

- **WHEN** a repository has an active blanket grant, `deploy_hold` is false, and an admin takes its release ownership
- **THEN** `GET /api/v1/repos/{repoId}/deploy-auth` reports `active: true` and `effective: false`, and the repository's connected workers are pushed a `DeployAuthState` with `effective: false`
- **AND** when the admin returns release ownership, `effective` is `true` again and is pushed again; an unreadable release-owner record reports `effective: false`

### Requirement: Server-backed PR ready action and `gate:draft-pr` approval flow

`lotan-server` SHALL expose `POST /api/v1/repos/{repoId}/prs/{number}/ready` (audit action `pr.ready`), admitted for a repo-scoped supervisor token or human admin. The JSON request body (`DisallowUnknownFields`) SHALL require `headSha` and a trimmed `reason` of at most `maxActionReasonBytes` bytes, and SHALL accept optional `beadId` and `approvalId`. The handler SHALL enforce release ownership (`409 release-owned-by-other`), head pinning (`409 head-moved`), release-PR refusal (`409 release-pr-refused` for Release Please and `release-bump/` PRs), `needs-human` label refusal on the PR or any candidate bead the branch maps to (`409 pr-needs-human`), and fail-closed bead resolution (`epic/<id>` and `sched/<slug>[-g<N>]`, refusing with `409 bead-mismatch`, `409 bead-required`, `409 bead-ambiguous`, or `409 bead-lookup-truncated` if any tracker listing reaches its limit; on `sched/<raw>`, candidates are the union of beads across all statuses matching `<raw>` and, when `<raw>` ends with a generation suffix `-g<N>` (`N >= 2`, no leading zeros), the stripped slug, and `needs-human` and `gate:draft-pr` apply if any candidate in that union carries them, even when `beadId` is passed explicitly). When either the PR or any candidate bead the branch maps to carries `gate:draft-pr`, the route SHALL require a human-approved `hub_approvals` card of kind `pr-ready` pinned to `(hubRepoId, prNumber, headSha)` (deterministic ID `pr-ready-<sha256[:16]>`, decided by a human admin via the dashboard or `POST /api/v1/approvals/{id}/decide`), opening a pending card and returning `409 approval-required` when absent and returning `409 approval-mismatch` on mismatched or cross-repo `approvalId`. On success it SHALL invoke `MarkPRReady`, publish `ChangeReleaseTrain`, audit `pr.ready` with the caller's `reason`, and return `200` with `{ready: true, number, headSha, alreadyReady, beadId?, approvalId?, warnings?}`.

#### Scenario: Gated draft PR opens a human-only approval card and succeeds once approved

- **WHEN** a repo-scoped supervisor calls `POST /api/v1/repos/{repoId}/prs/{number}/ready` for a draft PR whose bead carries `gate:draft-pr` without a human-approved card for its current head SHA
- **THEN** `lotan-server` opens a pending `pr-ready` approval card pinned to `(repoId, number, headSha)`, returns HTTP `409 approval-required` with `approvalId` and `approval: "pending"`, audits `pr.ready` as `denied` with the caller's `reason` and `refusalCode`, and makes no GraphQL mutation
- **AND** once a human admin approves that card via `POST /api/v1/approvals/{id}/decide`, retrying `POST /api/v1/repos/{repoId}/prs/{number}/ready` at the same `headSha` marks the PR ready over GraphQL, audits `pr.ready` as `ok`, and returns HTTP `200` with `ready: true` and `approvalId`

#### Scenario: Moved head, release PR, and needs-human PRs are refused before touching the forge

- **WHEN** `POST /api/v1/repos/{repoId}/prs/{number}/ready` targets a PR whose head differs from `headSha`, a Release Please or `release-bump/` PR, or a PR or resolved bead carrying `needs-human`
- **THEN** `lotan-server` returns HTTP `409` (`head-moved`, `release-pr-refused`, or `pr-needs-human`), audits `pr.ready` as `denied` with the caller's `reason`, and does not invoke `MarkPRReady`
