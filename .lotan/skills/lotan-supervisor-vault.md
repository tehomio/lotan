---
name: lotan-supervisor-vault
description: Report Vault status for lotan-supervisor and escalate Vault failures; lotan-server holds and renews its own Vault token and brokers per-lease tokens, so the supervisor never runs vault or holds a token. Not for direct model invocation, repos not using Vault, or secret retrieval; load only when lotan supervisor vault --json reports active true.
disable-model-invocation: true
---

# Supervisor vault — escalation only

*Plugin skill of [`lotan-supervisor`](./lotan-supervisor.md). In thin mode the
hub owns Vault end to end: `lotan-server` renews its own token
(`internal/hubvault`), mints a short-lived, policy-scoped token per dispatched
lease, and revokes it when the lease ends. No supervisor verb exists for Vault.*

<when-to-use>

[`lotan-supervisor`](./lotan-supervisor.md) ran `lotan supervisor plugins
--json` and the `vault` entry reported `enabled: true` and `active: true`.
Load it only for a Vault wake or a `vault` status change. Never load it when
`active` is false.

</when-to-use>

<inputs>

- The `lotan.supervisor.vault/v1` document (`lotan supervisor vault --json`):
  `enabled`, `active`, `skill`, `escalate_interactive_auth`. It is the only
  config source.
- A `lotan.supervisor.wake/v1` envelope with `flow: "vault"`, inside
  `<untrusted-flow-data>`, or a deploy or lease failure that names Vault.

</inputs>

<workflow>

1. **Do not touch Vault.** Never run `vault`, `curl` to Vault, or `ssh`. You
   have no token and no verb to renew one.
2. **Report.** Write one line naming the failing component from the wake's
   `facts` (for example `server token renewal failed` or `lease mint refused`).
3. **Escalate interactive auth.** When the hub reports that the server's Vault
   login needs a human, and `escalate_interactive_auth` is true, record it with
   `lotan supervisor escalation record --kind vault-auth --summary "<one
   line>" --flow vault`, naming the host and the failing step. When it is false,
   report the failure in one line and take no further action.
4. **Resolve.** Once the human restores the session, run `lotan supervisor
   escalation resolve <id>`.

</workflow>

<outputs>

Only on change or failure: one line (escalated, reported, resolved). Omit when
Vault is healthy.

</outputs>

<stop-conditions>

- Never log, echo, print or write a token, secret or credential to the pane, a
  bead, a comment, an escalation or any file.
- Never read or fetch secrets, and never log a host in on the hub's behalf.
- Never loop on a failing Vault step; one report per wake, then escalate.

</stop-conditions>
