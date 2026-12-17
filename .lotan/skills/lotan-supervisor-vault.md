---
name: lotan-supervisor-vault
description: Keep each host's Vault session alive on behalf of lotan-supervisor by renewing tokens on a cadence and escalating when interactive auth is needed. Not for direct model invocation, repos not using Vault, or secret retrieval; load only when lotan supervisor vault --json reports active true.
disable-model-invocation: true
---

# Supervisor vault — session keepalive

*Plugin skill of [`lotan-supervisor`](./lotan-supervisor.md). `lotan init` and
deploys depend on an active session and never log in themselves.*

<when-to-use>

[`lotan-supervisor`](./lotan-supervisor.md) ran `lotan supervisor plugins
--json` (or `lotan supervisor vault --json`) and the `vault` entry reported
`enabled: true` and `active: true`; Vault is in use (`[telemetry]` `vault_*`
settings or the repo's deploy adapter uses Vault). Never load it or touch Vault
when `active` is false or the command fails.

</when-to-use>

<inputs>

The `lotan.supervisor.vault/v1` document (`lotan supervisor vault --json`),
re-read each cycle: `scope`, `repo_root`, `enabled`, `active`, `skill`,
`renew_interval_minutes`, `escalate_interactive_auth`.

- It is the only config source; never read `[supervisor.vault]` from the repo
  or `.agents/lotan.toml`.
- The set of hosts to keep logged in: every instance host the supervisor
  manages (run the same commands over `ssh <host>` for remote ones).

</inputs>

<workflow>

On startup and every `renew_interval_minutes` (not more often), for each host:

1. **Check validity:** `vault token lookup -format=json | jq '.data | {ttl,
   renewable, expire_time}'`; a valid, renewable token needs only step 2.
2. **Renew:** `vault token renew -format=json | jq '.auth |
   {lease_duration, renewable}'` (or redirect to `/dev/null`).
3. **Re-authenticate** when the token is expired or non-renewable and
   non-interactive auth is available: `vault login -no-print -method=<m>` with
   the configured method.
4. **Escalate** when interactive auth is required: with
   `escalate_interactive_auth` true, ask the human once for that host, naming
   the host and the failing command; with it false, report the failure in one
   line and take no further action.

</workflow>

<outputs>

Only on change or failure: one line per host (renewed, re-authenticated,
escalated, failed). Omit when every session is healthy.

</outputs>

<stop-conditions>

- Never log, echo, print or write a token, secret or `vault login` credential
  to the pane, a bead, a comment or any file.
- Never read or fetch secrets beyond `vault token lookup` / `renew` / `login`.
- Never loop on a failing login: one attempt per cycle, then escalate or
  report.
- Never log a host in on behalf of `lotan init` or a deploy; they only use an
  already-active session.

</stop-conditions>
