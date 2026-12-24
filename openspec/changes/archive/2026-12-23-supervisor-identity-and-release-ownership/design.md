# Design: Supervisor Identity & Release Ownership

## 1. Token selection

New local-only key `[server] supervisor_token_file`, with `$LOTAN_HUB_SUPERVISOR_TOKEN_FILE` winning over it. It follows the same file rules as `admin_token_file` and joins the paths a worker sandbox hides.

One helper replaces the direct `hubAdminTokenFile` calls on supervisor paths:

| Caller | Order |
|---|---|
| Supervisor runtime: `lotan supervisor run`, and any `lotan supervisor` verb with `LOTAN_SUPERVISOR_RUNTIME=1` (`internal/supervisorrun/harness_env.go:18` sets it for the harness) | supervisor token, then the admin order, with a warning |
| Everything else: a person's or session's shell, `lotan drain` | the admin order, unchanged |

- A configured but unreadable supervisor token file is an error. It never falls back, so a broken file cannot quietly restore admin power.
- The harness environment drops every `LOTAN_*` name that contains `TOKEN` (`isCredentialEnv`, `harness_env.go:71`). It would drop the new variable too, and the harness's own verbs would silently use the admin token. So `LOTAN_HUB_SUPERVISOR_TOKEN_FILE`, which holds a path and not a secret, is kept. The admin token variable is still dropped.
- The fallback warning is one line per process, written straight to stderr even where a caller passes no logger (`supervisor_decide_cmd.go:182`). `lotan supervisor status --json` gains `hub_credential: "supervisor" | "admin-fallback"`, computed from the local configuration.
- The runtime marker is not a security boundary: the harness runs as the same OS user and can read the admin token file. Decision 1 accepts this.

**Rejected:** choosing by command name alone. A person also runs `lotan supervisor pr merge --override`, and needs the admin token there.

## 2. Actor names

- `internal/hubserver/auth.go`: the admin token file gets the reserved name `admin-token-file` and the dashboard session cookie `dashboard`. A server started with `--insecure-no-auth` records `insecure-no-auth`. `MintToken` and `LoadAuthConfig` (`internal/hubserver/tokens.go`) refuse these reserved names. Role and access do not change.
- The CLI sends `X-Lotan-Actor: supervisor/<id>` from the supervisor runtime. The hub stores it as `detail.declaredActor` when it matches `^[a-z]+/[A-Za-z0-9._-]{1,64}$` and drops it otherwise. It is a hint for a supervisor on an admin token and never affects access.
- `supConn` already keeps the stream's principal. `SupervisorInfo` (`http.proto:102`) gains the additive field `credential_role`, so the dashboard can show the warning.

## 3. Release owner

One JSON record per repository in `hub_flow_state` (`flow_name = "release-owner"`, `state_key = <hubRepoId>`):

```json
{"schema":"lotan.release.owner/v1","ownerRole":"admin","ownerName":"aaron","ownerTokenId":"…",
 "prs":[510],"epics":["lotan-lgw5"],"note":"0.17.0 by hand","takenAt":"…","lastActiveAt":"…","generation":3}
```

No record means the supervisor owns the release.

| Route | Who | Effect |
|---|---|---|
| `GET /api/v1/repos/{repoId}/release-owner` | admin, scoped supervisor | current owner |
| `PUT …/release-owner` (`{"prs"?,"epics"?,"note"?,"expectedGeneration"?}`) | admin only | the caller takes over; `409 owner-changed` when `expectedGeneration` is stale |
| `DELETE …/release-owner` | admin only | returns the release to the supervisor |

Changes are audited (`release_owner.take`, `release_owner.return`), publish the existing `release-train` SSE event and wake the supervisor (`release-owner-changed`, `actionable`).

**What a supervisor token is refused** (`409 release-owned-by-other`, naming the owner, audited `denied`) while an admin owns the release:
- merge, closeout and update-branch on a listed PR, and on any Release Please PR of the repository;
- `bead create` with `fixesBead` equal to a listed epic or one of its children. This is the `lotan-9p9s` case. The hub looks up the bead's parent in the tracker; if that lookup fails, the request is refused with `503`;
- `deploy run` for the repository.
- manual rollback. Added by commit fb520bf3; the canonical specs are authoritative where this list differs.

Reads, escalations, answers and unrelated work are not affected.

**Hub flows:** closeout and `ReleasePRManager` skip merges of listed PRs and Release Please PRs while an admin owns the release. Branch sync, CI nudges, tracking and approval cards continue.

**Admins who are not the owner:** the action runs. The reply gains `warnings: ["release-owned-by:<name>"]`, the audit row gets `detail.ownerConflict: true`, and the CLI prints the warning. A supervisor on an admin token counts as such a non-owner: it is warned, not refused.

**Stale ownership:** ownership never expires by itself. After 12 hours without an action by the owner, the hub raises one `release-owner-idle` escalation.

**Rejected:** a new table (it would take a migration number from the planned queue) and an expiring lease (it could hand a half-done release back to the supervisor).

## 4. CLI and dashboard

- `lotan release owner [--hub-repo R] [--json]`, `… take [--pr N]… [--epic ID]… [--note T]`, `… return`. `runReleaseSubcommand` dispatches the exact word `owner`; `lotan release --run …` stays as it is. `lotan-xc5p6` adds its own words to the same dispatch.
- Dashboard: owner line with **Take over** and **Return to supervisor** (confirmation dialog) on the Release Train view, and an "Admin token" warning on the supervisor card. The dashboard session takes over as `dashboard`.
- Skill `lotan-supervisor.md`: read the owner before release work; on `release-owned-by-other`, report and stop; never retry.

## 5. Failure modes

| Case | Behavior |
|---|---|
| Owner record unreadable | supervisor release actions `503`; admin actions proceed with a warning |
| Supervisor token revoked | `401`; the supervisor reports it and does not fall back |
| Token scope misses a repository | `403` for that repository only |
| Older hub without the routes | the CLI reports "hub does not support release ownership"; the supervisor carries on as today |
| Older supervisor binary | keeps using the admin token; the dashboard shows the warning |

## 6. Testing

Unit tests cover token order by caller, no fallback on an unreadable file, reserved names, header validation, owner generations and each refusal. The dashboard uses `hubui:test` and `hubui:verify`. The skill change needs `lotan skill eval`.

## IT Impact

No new scenario: with all planned epics Tier 1 already reaches its limit of 60.

| Action | ID | Protects |
|---|---|---|
| `update` | `IT-HUB-01` | named actors in the audit log; a supervisor token refused on a human-only route; owner take, refusal, admin warning, return |
| `update` | `IT-SUP-01` | the supervisor runtime prefers its own token, warns on admin fallback and fails on an unreadable file |

Spec bindings: all three `supervisor-server-actions` requirements and the `web` requirement bind to `IT-HUB-01`; the `cli` and `configuration` requirements bind to `IT-SUP-01`. `internal/itaudit/manifests.go` registers the three routes.
