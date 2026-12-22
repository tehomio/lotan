# Proposal: Supervisor Identity & Release Ownership (`supervisor-identity-and-release-ownership`)

Phase 1 of giving release control to the supervisor. Phase 2 is `supervisor-release-control`.

## Problem

1. **The supervisor acts as the hub admin.** `lotan supervisor run` and every `lotan supervisor` verb read the admin token (`internal/cli/hub_admin_token.go:19`, `supervisor_run_cmd.go:342`, `supervisor_server_actions.go:215`, since `lotan-sf8w`). So in production the hub's human-only routes, the admin-only `override` and the budget override do not bind it. Only skill text does. `lotan-xc5p6` and `lotan-q1xvd` both rely on the hub refusing it.
2. **The audit log cannot tell actors apart.** The admin token file has no name, so its rows have `actorRole: "admin"` and an empty `actorName` and `actorTokenId`, whether Aaron, a session or the supervisor acted.
3. **Nobody owns a release.** On 2026-12-22 a hand-run session and the supervisor worked the same release without knowing it. Both fixed the same `#510` skill problem (`lotan-9p9s` and commit `03466746`).

## Live evidence

- `lotan supervisor audit --hub-repo tehomio/lotan --since 2026-12-22T19:30:00Z --json`: the supervisor's `bead.create_drain` on `lotan-9p9s` (22:08 UTC) and `bead.unblock` on `lotan-64ns.10` (21:54 UTC) are logged exactly like the session's `pr.merge` on `#477` and `#576`: `admin`, no name, no token id.
- `~/.lotan/config.toml` on `arinn-desktop` sets `[server] admin_token_file`; no supervisor token is configured.
- The server side already exists: `lotan-server token mint --role supervisor` and `role = "supervisor"` in `--auth-config`.

## Scope

### In scope
- A supervisor token setting that the supervisor runtime uses first, with a visible warning when it falls back to an admin token.
- Names in the audit log for every actor, including the admin token file and the dashboard session.
- One recorded release owner per repository, with take over and return, enforced for supervisor tokens and advisory for admins.
- Dashboard and CLI display of both.
- A post-merge step that mints the tokens and switches `arinn-desktop` over.

### Out of scope
- Refusing an admin token for the supervisor (decisions 1 and 2).
- Release plans, runs, rollout, fleet updates and soaks (Phase 2).
- Hiding the admin token file from the supervisor's own OS user.

## Settled decisions

Decided by Aaron on 2026-12-22. The full list is in `openspec/changes/supervisor-release-control/proposal.md`; these apply here.

1. **Identity:** "Own token, no refusal". The supervisor gets its own named, repo-scoped supervisor token; people and sessions get named admin tokens. An admin token still works for the supervisor, with a warning.
2. **Admin token and release control:** "No, a warning is enough". Aaron was told that a supervisor on an admin token could approve its own plan, including destructive steps, and accepted that.
4. **Sequencing:** "Two phases". This phase does not depend on `lotan-xc5p6` and can ship early.
5. **Repos:** `lotan`, `tevel` and `zaphon` from the start.
6. **Ownership:** "One owner, recorded on the hub". The supervisor owns by default; an admin takes over with one command. While someone else owns the release, the hub refuses the supervisor's release actions and it only reports. Admin actions by a non-owner work, but warn and are logged.
16. **Order and other repositories:** Phase 1 ships as its own release between 0.17.0 and `lotan-xc5p6`, because `lotan-xc5p6` relies on the hub refusing the supervisor. The `tevel` and `zaphon` companion epics are filed at publish, blocked by the `lotan` release they need. Neither plan is added to the drain list at publish.

## Accepted risk

Until the token switch is done, and whenever the supervisor falls back to an admin token, the hub cannot refuse it anything. The warning shows in the supervisor log, `lotan supervisor status` and the dashboard.

## Blast radius and rollback

- No database migration: the owner record uses the existing `hub_flow_state` table, so the planned migration numbers v7 to v11 do not move.
- Additive proto field, routes and config key. Without the new key, token selection is as before plus a warning. With no owner recorded, the supervisor owns the release and nothing is refused.
- Rollback: older binaries ignore the owner record. Remove `[server] supervisor_token_file` before going back to an older `lotan`, which refuses unknown keys.

## Affected public surfaces

`lotan/supervisor-server-actions`, `lotan/cli`, `lotan/configuration`, `lotan/web`.
