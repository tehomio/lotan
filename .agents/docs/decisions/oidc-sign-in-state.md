# Pending OIDC sign-ins travel sealed in the binding cookie

## Decision

The hub holds nothing for an OIDC sign-in that has not finished.
`oidcrp.Client.Begin` seals what the callback needs (start time, nonce, PKCE
verifier, callback URL, return address) into `Start.Binding`, which the hub
sets as the `lotan_oidc` / `__Host-lotan_oidc` cookie. `Finish` opens it.

- Sealing is AES-256-GCM. Each sign-in has its own key, HKDF-Expand (SHA-256)
  of a per-process random key (32 bytes from `crypto/rand` at `oidcrp.New`,
  memory only, never logged) and the sign-in's state. A key therefore seals
  exactly one message, however many sign-ins an unauthenticated caller starts,
  and a binding opens only together with its own state, so the browser binding
  needs no stored state and no comparison. The payload is a lean binary
  encoding, not JSON; the state is bound by the key rather than carried.
- Nothing is kept for a start, so starting sign-ins cannot fill anything. There
  is no cap and no `429 too-many-sign-ins`.
- Single use is a spent-state set: `Finish` refuses a state already in it
  before any provider call, and after the ID token, nonce and identity checks
  pass (before role mapping) inserts it atomically if absent; the loser of a
  race is `ErrInvalidState`. Only provider-verified sign-ins are added, so
  unauthenticated requests cannot grow the set; a sign-in with no access or a
  missing second factor spends its state too. A failed callback does not burn
  the state: only a verified sign-in does.
- Expiry is ten minutes on the monotonic clock since the `Client` started
  (`created` is a duration from `epoch`), so a wall-clock step neither expires
  a pending sign-in nor revives a spent one. Spent states are dropped once
  they are older than that.
- `oidcrp.MaxReturnLen` (2 KiB) is the single size bound: it keeps the
  Set-Cookie within the 4096 bytes a browser keeps (about 3030 bytes at the
  bound, about 360 for an ordinary return address).
- The hub runs as one process. A restart, or another replica, cannot open the
  binding, so a sign-in in flight fails and is retried. Replicas would need a
  shared key and a shared spent-state store.

## Rejected routes

- A capped table of pending sign-ins in the hub: an unauthenticated flood fills
  it and locks every SSO sign-in out for ten minutes (the bug this replaced).
- Evicting the oldest entry instead of refusing: a flood still evicts real
  sign-ins faster than a person finishes one.
- Per-client limits on starting a sign-in: needs a trusted-proxy / client-IP
  setting, collapses to a global cap behind a reverse proxy, and still leaves a
  table to fill.
- Pending sign-ins as rows in the hub store: unauthenticated database writes
  and a migration; right only for several replicas, together with a shared key.
- One cookie per sign-in: a hostile page could pile up 3 KB cookies.
