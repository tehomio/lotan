# Hub sign-in through OpenID Connect

## Problem

The hub knows one human identity, the admin token. Pasting it into the browser creates a cookie derived from that token: it never expires, it
cannot be revoked without rotating the token, and every action is recorded as `dashboard`. There is no read-only or limited human role.
Cookie-authenticated requests are also not checked for origin, except for terminal attach, so a page on a sibling host of the same site
could submit them.

## Scope

### In scope

- Optional sign-in through any OpenID Connect provider, with roles mapped from groups.
- Human roles `viewer`, `operator` and `admin`; expiring, revocable sessions; second-factor and re-authentication rules.
- Audit rows that name the person, including token and terminal actions that write none today.
- Origin checks for every cookie-authenticated change, and an allow-list for a dashboard served from another origin.
- One "Sign in with SSO" button in the embedded dashboard.

### Out of scope

- Any change to worker, supervisor or webhook credentials, gRPC, or bearer-token clients.
- Provider-specific behaviour, other dashboard changes, SAML, or user management in the hub.

## Settled decisions

1. The feature is generic OIDC. No deployment-specific name or value belongs in this repository.
2. The admin token stays as a fallback.
3. The embedded dashboard is otherwise frozen (security fixes only); the SSO button is the one exception.
4. With no OIDC configuration the hub behaves as it does today, except for the origin check.

## Live evidence

- `internal/hubserver/auth.go:1249`: `Secure: r.TLS != nil`, so the cookie is not `Secure` behind a TLS-terminating proxy.
- `internal/hubserver/http.go:632`: request bodies are decoded without checking the content type.
- `internal/hubstore/migrations.go`: latest migration is v10. Pull request #685 (open) also edits this file and `auth.go`.
