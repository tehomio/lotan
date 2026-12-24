# Design: hub-oidc-login

## Configuration

`--oidc-config <file>` (TOML): issuer, client id, client-secret file, public URLs, scopes, groups claim, role map, optional admin
subjects, second-factor rules and session lifetimes. An unknown key or invalid value stops startup and names the key. Without the flag no
OIDC route is served. `--oidc-config` together with `--insecure-no-auth` is refused. Allowed origins stay in the existing `--allowed-origins`, which
is the only source; for credentialed CORS an entry must match scheme and host.

## Sign-in

Authorization code flow with PKCE, and a single-use state and nonce bound to the browser. The ID token's issuer, audience, signature, nonce and
expiry are verified. The hub may be served under several hosts: the callback address is built from the request host, which must be one of the
configured public URLs, and the session belongs to that host. After sign-in the browser returns to a path on the hub or to a page on an exact
allowed origin; anything else goes to the hub's root. A pending sign-in travels sealed in the binding cookie (AES-256-GCM under a key derived from the sign-in's state and a per-process random key), so it opens only on the process that started it, only with its own state, and only for ten minutes; the hub holds nothing for an unfinished sign-in and remembers only the states the provider verified, refusing each a second time. The 2 KiB return-address cap keeps the cookie under 4096 bytes. The hub runs as one process.

## Roles

| Role | May |
|---|---|
| `viewer` | read hub state and streams |
| `operator` | viewer, plus routine actions: answer, drain, unblock, abort, clear |
| `admin` | everything the admin token can do in the browser |

The highest mapped role wins; a user with none gets no session. An optional list of subjects restricts `admin`, so a group change alone cannot
grant it. OIDC admins use the existing admin role. `viewer` and `operator` are new values. Today `requireAuth` lets every role except worker and
supervisor through, so the default-deny table sits **in `requireAuth`**, before any handler, and admits the new roles route by route. **A new route is admin-only until it is classified.**

## Sessions

A random id, stored only as a hash, in a new `hub_sessions` table. Defaults: 8 hours idle, 24 hours absolute. Revocable by id or subject through
the API and `lotan-server session revoke`. The cookie is `HttpOnly`, `SameSite=Lax` and, when the public URL is HTTPS, `Secure` with the
`__Host-` prefix. There are no refresh tokens, so a removed group takes effect at expiry or revocation.

**Re-authentication.** Minting or revoking tokens, starting or attaching terminals, deploy, rollback, merge, waivers and dangerous approvals
need a sign-in within the last 15 minutes. Otherwise the answer is `403 step-up-required`.

## Origin

A cookie-authenticated request that can change state must carry an `Origin` equal to the request host or an allowed origin. Allowed origins
get credentialed CORS, including on the event stream; preflight is answered before authentication. Bearer requests, and requests to a hub that
runs without authentication, are unaffected. Terminal attach uses the same list.

## Audit names

People are recorded as `oidc:<username>` with the provider subject. The prefix cannot collide with token names or the reserved hub names, and the
existing reserved, look-alike and invisible-character checks apply to the username. Token names starting with `oidc:` are refused.

## Fallback

The admin token still signs in through the API, CLI and dashboard. It has full admin rights without re-authentication, and each use is audited.

## Failure modes

| Failure | Effect |
|---|---|
| Provider unreachable at startup | the hub starts; sign-in retries discovery and reports it is unavailable |
| Provider unreachable later | existing sessions continue until expiry; new sign-ins fail; the token fallback works |
| Hub restart during sign-in | that sign-in fails and is retried by the user |

Rejected: trusting identity headers from a proxy (any client that reaches the port could forge them), refresh tokens (a stored
long-lived credential for a small gain), a capped table of pending sign-ins in the hub (an unauthenticated flood fills it and locks
sign-in out), and per-client limits on starting a sign-in (they need a trusted-proxy decision and still leave a table to fill).

## Order with other work

Use the next free migration number at merge time. Rebase on #685 if it lands first and classify its deploy-authorization routes.

## IT Impact

- **Add:** one hermetic journey with a fake provider: sign in, act, re-authenticate, revoke, refused. An upgrade test from the previous schema.
- **Update:** none.
- **Retire:** none.
